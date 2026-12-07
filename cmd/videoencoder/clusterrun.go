package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/conf"
	"github.com/scottlaird/videoencoder/internal/cluster/enroll"
	"github.com/scottlaird/videoencoder/internal/cluster/master"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
	"github.com/scottlaird/videoencoder/internal/cluster/worker"
	"github.com/scottlaird/videoencoder/internal/config"
)

// version is this build's VCS revision, or "dev".
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	rev, dirty := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "+"
	}
	return rev
}

// pkiDir is the default cluster directory.
func pkiDir() string { return pki.DefaultDir() }

// clusterFlags are the flags master, worker and the client commands
// share.
func clusterFlags(fs *flag.FlagSet) (dir, confDir *string) {
	return fs.String("dir", pki.DefaultDir(), "cluster directory: keys and certificates"),
		fs.String("conf", conf.Dir(), "directory for master.yaml, worker.yaml and client.yaml")
}

// runMaster runs "videoencoder master".
func runMaster(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("videoencoder master", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir, confDir := clusterFlags(fs)
	takeOver := fs.Bool("take-over", false, "take the goal directory from another master that hasn't released it; only once that master is known to be down")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var mc conf.Master
	if err := conf.Load(filepath.Join(*confDir, conf.MasterFile), &mc); err != nil {
		return fmt.Errorf("%w (run videoencoder cluster init first)", err)
	}
	ca, err := pki.LoadCA(*dir)
	if err != nil {
		return err
	}
	reg, err := pki.LoadRegistry(filepath.Join(*dir, pki.RegistryFile))
	if err != nil {
		return err
	}
	keyPath, certPath := filepath.Join(*dir, pki.ServerKeyFile), filepath.Join(*dir, pki.ServerCert)
	server, err := pki.NewKeypair(keyPath, certPath)
	if err != nil {
		return err
	}
	m := master.New(ca, reg, server, version())
	// Workers running tasks from before a restart reconnect within a
	// heartbeat or two; give them that long before handing out work.
	m.AdoptGrace = 15 * time.Second
	globalPath := config.DefaultGlobalPath()
	if m.Paths, err = config.LoadPaths(globalPath); err != nil {
		return err
	}
	m.Exec, m.Check = goalExec(m, globalPath), goalCheck(globalPath)
	gdir, err := goalDir(mc, m.Paths)
	if err != nil {
		return err
	}

	listen := mc.Listen
	if listen == "" {
		listen = ":" + conf.DefaultPort
	}
	ln, err := master.Listen(listen)
	if err != nil {
		return err
	}
	g, ctx := newGroup(ctx)
	if err := m.LoadGoals(ctx, gdir, *takeOver); err != nil {
		g.cancel()
		return err
	}
	// Only once the lock is ours: what's learned lives beside the goals.
	if err := m.LoadLearned(filepath.Join(gdir, master.LearnedFile)); err != nil {
		slog.Warn("Starting without learned speeds", "err", err)
	}
	if err := m.LoadSettings(filepath.Join(gdir, master.SettingsFile)); err != nil {
		slog.Warn("Starting without workers' saved settings", "err", err)
	}
	slog.Info("Master listening", "api", listen, "address", mc.Address, "goals", gdir)
	g.Go(func() error { return m.Serve(ctx, ln) })

	statusAddr := ":8480"
	if mc.Status.Listen != nil {
		statusAddr = *mc.Status.Listen
	}
	if statusAddr != "" {
		sln, err := master.Listen(statusAddr)
		if err != nil {
			return err
		}
		slog.Info("Status page listening", "addr", statusAddr, "tls", mc.Status.TLS)
		g.Go(func() error { return m.ServeStatus(ctx, sln, mc.Status.TLS) })
	}
	g.Go(func() error {
		for {
			if err := m.RenewOwn(keyPath, certPath); err != nil {
				slog.Warn("Couldn't renew the master's certificate", "err", err)
			}
			if api.Sleep(ctx, 24*time.Hour) != nil {
				return nil
			}
		}
	})
	err = g.Wait()
	m.ReleaseGoals()
	return err
}

// memberClient is a client for the master, as this host's member
// certificate for file's role, with the master's address from file in
// confDir.
func memberClient(dir, confDir, file string) (*api.Client, *pki.Keypair, error) {
	var addr string
	path := filepath.Join(confDir, file)
	switch file {
	case conf.WorkerFile:
		var w conf.Worker
		if err := conf.Load(path, &w); err != nil {
			return nil, nil, err
		}
		addr = w.Master
	default:
		var c conf.Client
		if err := conf.Load(path, &c); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil, fmt.Errorf("no %s: this host isn't enrolled as a client (videoencoder cluster enroll --role client, on the master)", path)
			}
			return nil, nil, err
		}
		addr = c.Master
	}
	base, err := conf.MasterURL(addr)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	role := pki.RoleClient
	if file == conf.WorkerFile {
		role = pki.RoleWorker
	}
	own, err := pki.NewKeypair(filepath.Join(dir, pki.KeyFile), pki.OwnCert(dir, role))
	if err != nil {
		return nil, nil, err
	}
	ca, err := pki.LoadCert(filepath.Join(dir, pki.CACertFile))
	if err != nil {
		return nil, nil, err
	}
	return api.NewClient(base, pki.ClientConfig(own, ca)), own, nil
}

// runWorker runs "videoencoder worker".
func runWorker(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("videoencoder worker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir, confDir := clusterFlags(fs)
	check := fs.Bool("check", false, "print what this worker would report, and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	facts := enroll.Facts()
	paths, err := config.LoadPaths(config.DefaultGlobalPath())
	if err != nil {
		return err
	}
	// worker.yaml is optional for --check, which reports what this host
	// would offer before it's enrolled.
	var wc conf.Worker
	wcPath := filepath.Join(*confDir, conf.WorkerFile)
	if err := conf.Load(wcPath, &wc); err != nil && (!*check || !errors.Is(err, os.ErrNotExist)) {
		return fmt.Errorf("%w (enroll this host first: videoencoder cluster enroll, on the master)", err)
	}
	ffmpegBin := wc.FFmpeg
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}
	slog.Info("Finding this host's encoders: a test encode of each hardware encoder", "ffmpeg", ffmpegBin)
	encoders, devices, err := worker.Detect(ctx, ffmpegBin, wc.Devices, nil)
	if err != nil {
		return fmt.Errorf("listing %s's encoders: %w", ffmpegBin, err)
	}
	probe := &worker.Worker{Caps: api.Caps{Encoders: encoders, Devices: devices, Budget: api.Resources{Threads: wc.Threads, MemoryGB: wc.MemoryGB}}}
	caps := probe.FilledCaps()
	if *check {
		w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		for _, k := range []string{"hostname", "os", "arch", "cpus", "memory_gb", "ffmpeg"} {
			fmt.Fprintf(w, "%s\t%s\n", k, facts[k])
		}
		for _, root := range slices.Sorted(maps.Keys(paths)) {
			note := ""
			if !worker.Reachable(paths[root]) {
				note = "  (missing or empty, as if not mounted: no tasks for it)"
			}
			fmt.Fprintf(w, "root %s\t%s%s\n", root, paths[root], note)
		}
		var hw []string
		for _, e := range encoders {
			if api.DeviceKind(e) != "" {
				hw = append(hw, e)
			}
		}
		fmt.Fprintf(w, "encoders\t%d, of which hardware: %s\n", len(encoders), orNone(hw))
		for _, d := range devices {
			path := d.Path
			if path == "" {
				path = "(default)"
			}
			fmt.Fprintf(w, "device %s\t%s %s, %d sessions\n", d.Kind, path, d.Model, d.Sessions)
		}
		fmt.Fprintf(w, "budget\t%g threads, %.1f GB\n", caps.Budget.Threads, caps.Budget.MemoryGB)
		return w.Flush()
	}
	client, own, err := memberClient(*dir, *confDir, conf.WorkerFile)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		slog.Warn("This host's global config maps no logical roots (paths:), so it can't take any tasks")
	}
	w := &worker.Worker{Client: client, Own: own, Version: version(), Facts: facts, Cost: wc.Cost,
		Paths: paths, Tools: map[string]string{"ffmpeg": ffmpegBin}, Caps: caps,
		// Hourly, while idle: a device added, removed or fixed is
		// noticed without a restart.
		Recheck: func(ctx context.Context) ([]string, []api.Device, error) {
			return worker.Detect(ctx, ffmpegBin, wc.Devices, nil)
		}}
	slog.Info("Encoders found", "count", len(encoders), "devices", len(devices), "threads", caps.Budget.Threads, "memory_gb", caps.Budget.MemoryGB)
	err = w.Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// runWorkers runs "videoencoder workers": the list of workers, from the
// master.
func runWorkers(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("videoencoder workers", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir, confDir := clusterFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := memberClient(*dir, *confDir, conf.ClientFile)
	if err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return controlWorker(ctx, client, fs.Args(), stdout)
	}
	var ws []api.Worker
	if _, err := client.Do(ctx, http.MethodGet, api.PathWorkers, nil, &ws); err != nil {
		return err
	}
	if len(ws) == 0 {
		fmt.Fprintln(stdout, "No workers have connected since the master started.")
		return nil
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "WORKER\tSTATE\tTASKS\tIN USE\tHARDWARE\tSPEEDS\tCOST\tLAST SEEN\tHOST")
	for _, wk := range ws {
		state := wk.State
		if !wk.Connected {
			state = "disconnected"
		}
		var hw []string
		for _, d := range wk.Caps.Devices {
			s := fmt.Sprintf("%s×%d", d.Kind, d.Sessions)
			if slices.ContainsFunc(wk.Quarantined, func(q api.Device) bool { return q.Kind == d.Kind && q.Path == d.Path }) {
				s += " (out of use)"
			}
			hw = append(hw, s)
		}
		use := fmt.Sprintf("%.0f/%.0f threads", wk.InUse.Threads, wk.Caps.Budget.Threads)
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%g\t%s ago\t%s\n", wk.Name, state, len(wk.Tasks), use, orNone(hw), speeds(wk.Speeds), wk.Cost,
			time.Since(wk.LastSeen).Round(time.Second), describeFacts(wk.Facts))
	}
	return w.Flush()
}

// controlWorker runs "workers drain|pause|resume|bounce NAME" and
// "workers cost NAME COST [--save]".
func controlWorker(ctx context.Context, client *api.Client, args []string, stdout io.Writer) error {
	usage := errors.New("usage: videoencoder workers [drain|pause|resume|bounce NAME | cost NAME COST [--save]]")
	save := slices.ContainsFunc(args, func(a string) bool { return a == "--save" || a == "-save" })
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--save" || a == "-save" })
	if len(args) < 2 {
		return usage
	}
	action, name := args[0], args[1]
	path := api.PathWorkers + "/" + url.PathEscape(name) + "/" + action
	switch action {
	case "drain", "pause", "resume":
		if len(args) != 2 || save {
			return usage
		}
		var w api.Worker
		if _, err := client.Do(ctx, http.MethodPost, path, nil, &w); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s: %s\n", w.Name, w.State)
	case "bounce":
		if len(args) != 2 || save {
			return usage
		}
		var r api.BounceReply
		if _, err := client.Do(ctx, http.MethodPost, path, nil, &r); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Bounced %d tasks on %s\n", len(r.Bounced), name)
	case "cost":
		if len(args) != 3 {
			return usage
		}
		cost, err := strconv.ParseFloat(args[2], 64)
		if err != nil || cost <= 0 {
			return fmt.Errorf("cost %q: want a number more than 0", args[2])
		}
		var w api.Worker
		if _, err := client.Do(ctx, http.MethodPost, path, api.CostRequest{Cost: cost, Save: save}, &w); err != nil {
			return err
		}
		how := "until it next connects"
		if save {
			how = "saved on the master"
		}
		fmt.Fprintf(stdout, "%s: cost %g, %s\n", w.Name, w.Cost, how)
	default:
		return usage
	}
	return nil
}

// runTasks runs "videoencoder tasks bounce LEASE".
func runTasks(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("videoencoder tasks", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir, confDir := clusterFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 || fs.Arg(0) != "bounce" {
		return errors.New("usage: videoencoder tasks bounce LEASE")
	}
	client, _, err := memberClient(*dir, *confDir, conf.ClientFile)
	if err != nil {
		return err
	}
	var r api.BounceReply
	if _, err := client.Do(ctx, http.MethodPost, api.PathTasks+url.PathEscape(fs.Arg(1))+"/bounce", nil, &r); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Bounced %s\n", strings.Join(r.Bounced, ", "))
	return nil
}

// speeds lists a worker's learned speeds by encoder family, relative to
// a typical 16-thread host: "svtav1 1.8×, x265 1.6×".
func speeds(s map[string]float64) string {
	var out []string
	for _, f := range slices.Sorted(maps.Keys(s)) {
		if f != "decode" {
			out = append(out, fmt.Sprintf("%s %.1f×", f, s[f]))
		}
	}
	if len(out) == 0 {
		return "not yet"
	}
	return strings.Join(out, ", ")
}

// group runs functions until the first fails, then cancels the rest:
// errgroup's essentials, without the dependency.
type group struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
	err    error
}

func newGroup(ctx context.Context) (*group, context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	return &group{cancel: cancel}, ctx
}

func (g *group) Go(f func() error) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		if err := f(); err != nil {
			g.once.Do(func() {
				g.err = err
				g.cancel()
			})
		}
	}()
}

// Wait waits for every function, and returns the first error.
func (g *group) Wait() error {
	g.wg.Wait()
	g.cancel()
	return g.err
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}
