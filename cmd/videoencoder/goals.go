package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/scottlaird/videoencoder/internal/bench"
	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/conf"
	"github.com/scottlaird/videoencoder/internal/cluster/master"
	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
	"github.com/scottlaird/videoencoder/internal/probe"
	"github.com/scottlaird/videoencoder/internal/progress"
	"github.com/scottlaird/videoencoder/internal/tui"
)

// goalOptions is what a goal asks for, as a local run's options.
func goalOptions(req api.GoalRequest, globalPath string) options {
	o := options{
		mode:       "render",
		publish:    !req.NoPublish,
		prune:      req.Prune,
		rebuild:    req.Rebuild,
		only:       req.Only,
		pipeline:   req.Pipeline,
		globalPath: globalPath,
		overrides:  maps.Clone(req.Overrides),
		paths:      req.Targets,
	}
	if req.Tune {
		o.mode = "tune"
	}
	if o.overrides == nil {
		o.overrides = map[string]any{}
	}
	return o
}

// goalExec runs goals on the master: a local render or tune, with
// ffmpeg sent to workers.
func goalExec(m *master.Master, globalPath string) master.GoalExec {
	return func(ctx context.Context, g api.Goal) error {
		runner := &master.Runner{M: m, Local: ffmpeg.ExecRunner{Stdout: os.Stderr, Stderr: os.Stderr}, Prober: probe.FFProbe{}}
		d := deps{
			runner:  runner,
			local:   runner.Local,
			chains:  runner,
			classes: m.DeviceClasses,
			exec:    bench.ExecExecutor{Stderr: os.Stderr},
			prober:  probe.FFProbe{},
			stdout:  io.Discard,
			// A resumed goal doesn't rebuild what it already rebuilt.
			rebuiltSince: g.Created,
			cluster:      m,
		}
		o := goalOptions(g.GoalRequest, globalPath)
		o.goal = g.ID
		return run(ctx, o, d)
	}
}

// goalCheck refuses a goal whose targets the master can't find or
// whose videos' configs don't load, before it's accepted.
func goalCheck(globalPath string) func(api.GoalRequest) error {
	return func(req api.GoalRequest) error {
		o := goalOptions(req, globalPath)
		paths, err := config.LoadPaths(globalPath)
		if err != nil {
			return err
		}
		args := make([]string, len(o.paths))
		for i, p := range o.paths {
			if _, _, ok := config.Split(p); !ok {
				return fmt.Errorf("%s: targets must be logical paths, such as webvideo:2026/20261101-foo", p)
			}
			if args[i], err = paths.Resolve(p); err != nil {
				return err
			}
		}
		its, err := items(args, config.Loader{GlobalPath: globalPath, Overrides: o.overrides})
		if err != nil {
			return err
		}
		if len(its) == 0 {
			return fmt.Errorf("no videos in %s", strings.Join(req.Targets, ", "))
		}
		for _, it := range its {
			r, err := it.loader.Load(it.video)
			if err != nil {
				return fmt.Errorf("%s: %w", it.video.Name, err)
			}
			p, _, err := usesPipeline(r, req.Pipeline)
			if err != nil {
				return fmt.Errorf("%s: %w", it.video.Name, err)
			}
			for _, s := range p.Stages {
				if _, err := r.WithProfile(s.Profile); err != nil {
					return fmt.Errorf("%s: stage %s: %w", it.video.Name, s.Name, err)
				}
			}
		}
		return nil
	}
}

// goalDir is where the master keeps goal files: state: in master.yaml,
// or the "state" logical root's goals/, or a directory on this host.
func goalDir(mc conf.Master, paths config.Paths) (string, error) {
	switch {
	case mc.State != "":
		return paths.Resolve(mc.State)
	case paths["state"] != "":
		return paths.Resolve("state:goals")
	}
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "videoencoder", "goals"), nil
}

// usingCluster reports whether this host sends work to a master: it
// has client.yaml and wasn't told --local.
func usingCluster(o options) bool {
	return !o.local && conf.Exists(filepath.Join(conf.Dir(), conf.ClientFile))
}

// clientFor is a client for the master, as this host's client
// certificate.
func clientFor() (*api.Client, error) {
	c, _, err := memberClient(pkiDir(), conf.Dir(), conf.ClientFile)
	return c, err
}

// goalRequest turns a local run's options into a goal: paths become
// logical, by this host's paths:.
func goalRequest(o options) (api.GoalRequest, error) {
	paths, err := config.LoadPaths(o.globalPath)
	if err != nil {
		return api.GoalRequest{}, err
	}
	req := api.GoalRequest{Pipeline: o.pipeline, Rebuild: o.rebuild, Only: o.only, NoPublish: !o.publish, Prune: o.prune, Tune: o.mode == "tune", Overrides: map[string]any{}}
	for _, p := range o.paths {
		if _, _, ok := config.Split(p); ok {
			req.Targets = append(req.Targets, p)
			continue
		}
		l, ok := paths.Logical(absOrSame(p))
		if !ok {
			return req, fmt.Errorf("%s isn't under any logical root in paths:, so the master can't find it; map its tree in %s, or use --local", p, o.globalPath)
		}
		req.Targets = append(req.Targets, l)
	}
	for k, v := range o.overrides {
		switch k {
		case "outdir", "streamdir":
			return req, fmt.Errorf("--%s isn't supported on the cluster yet; use --local", k)
		case "tune":
			// --jobs: the master runs every search at once.
		default:
			req.Overrides[k] = v
		}
	}
	return req, nil
}

// submit sends o to the master as a goal and watches it.
func submit(ctx context.Context, o options, stdout, stderr io.Writer, useTUI bool) error {
	req, err := goalRequest(o)
	if err != nil {
		return err
	}
	c, err := clientFor()
	if err != nil {
		return err
	}
	var g api.Goal
	if _, err := c.Do(ctx, http.MethodPost, api.PathGoals, req, &g); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Submitted goal %s to %s\n", g.ID, c.Base.Host)
	return watchGoal(ctx, c, g.ID, stderr, useTUI)
}

// watchGoal follows a goal's progress until it ends, in the terminal
// UI or as log lines; either way, encodes are logged as they start and
// end. Interrupting it detaches: the goal keeps running.
func watchGoal(ctx context.Context, c *api.Client, id string, stderr io.Writer, useTUI bool) error {
	var final *api.Goal
	follow := func(ctx context.Context) error {
		var err error
		final, err = streamGoal(ctx, c, id)
		return err
	}
	var err error
	if useTUI {
		err = tui.Run(ctx, "videoencoder goal "+id, os.Stderr, os.Stdout, "", func(ctx context.Context, out tui.Outputs) error {
			prev := slog.Default()
			slog.SetDefault(slog.New(tui.LogHandler(out.Log)))
			defer slog.SetDefault(prev)
			return follow(progress.AlsoReport(ctx, &progress.EncodeLog{}))
		})
	} else {
		err = follow(progress.WithReporter(ctx, &progress.EncodeLog{Logger: slog.New(slog.NewTextHandler(stderr, nil))}))
	}
	if final == nil {
		if ctx.Err() != nil {
			fmt.Fprintf(stderr, "Detached; goal %s keeps running. videoencoder watch %s to follow it, or videoencoder cancel %s.\n", id, id, id)
			return nil
		}
		return err
	}
	switch final.State {
	case api.GoalDone:
		fmt.Fprintf(stderr, "Goal %s done in %s\n", id, final.Ended.Sub(final.Created).Round(time.Second))
		return nil
	case api.GoalCancelled:
		return fmt.Errorf("goal %s was cancelled", id)
	default:
		return fmt.Errorf("goal %s failed: %s", id, final.Error)
	}
}

// streamGoal reports a goal's events through ctx until it ends,
// reconnecting if the stream breaks, and returns the ended goal.
func streamGoal(ctx context.Context, c *api.Client, id string) (*api.Goal, error) {
	b := api.Backoff{Min: time.Second, Max: 30 * time.Second}
	for {
		var final *api.Goal
		err := c.Stream(ctx, api.PathGoals+"/"+id+"/events", func(data []byte) error {
			var ev api.Event
			if err := json.Unmarshal(data, &ev); err != nil {
				return err
			}
			if ev.Goal != nil {
				final = ev.Goal
				return errStreamDone
			}
			progress.Report(ctx, ev.Progress())
			return nil
		})
		if final != nil {
			return final, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !api.Retryable(err) && err != nil {
			return nil, err
		}
		slog.Warn("Lost the master; reconnecting", "err", err)
		if api.Sleep(ctx, b.Next()) != nil {
			return nil, ctx.Err()
		}
	}
}

var errStreamDone = errors.New("stream done")

// runStatus runs "videoencoder status [GOAL]".
func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("videoencoder status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := clientFor()
	if err != nil {
		return err
	}
	if fs.NArg() == 0 {
		var gs []api.GoalSummary
		if _, err := c.Do(ctx, http.MethodGet, api.PathGoals, nil, &gs); err != nil {
			return err
		}
		if len(gs) == 0 {
			fmt.Fprintln(stdout, "No goals.")
			return nil
		}
		w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "GOAL\tSTATE\tVIDEOS\tELAPSED\tCURRENT\tTARGETS")
		for _, g := range gs {
			end := time.Now()
			if !g.Ended.IsZero() {
				end = g.Ended
			}
			fmt.Fprintf(w, "%s\t%s\t%d/%d\t%s\t%s\t%s\n", g.ID, g.State, g.Finished, g.Total,
				end.Sub(g.Created).Round(time.Second), g.Current, strings.Join(g.Targets, " "))
		}
		return w.Flush()
	}
	var st api.GoalStatus
	if _, err := c.Do(ctx, http.MethodGet, api.PathGoals+"/"+fs.Arg(0), nil, &st); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Goal %s: %s, submitted %s by %s\n", st.ID, st.State, st.Created.Local().Format(time.DateTime), st.By)
	fmt.Fprintf(stdout, "Targets: %s\n", strings.Join(st.Targets, " "))
	if st.Error != "" {
		fmt.Fprintf(stdout, "Error: %s\n", st.Error)
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	for _, v := range st.Videos {
		fmt.Fprintf(w, "%s\t%s\t%s\n", v.Name, v.Status, v.Error)
		tasks := make([]progress.Task, len(v.Tasks))
		for i, t := range v.Tasks {
			tasks[i] = t.Task()
		}
		// A batch is two lines, how it's doing and the encodes it
		// makes; other tasks are one, in columns. Lines without tabs
		// end tabwriter's column blocks, so the two don't mix.
		for _, g := range progress.Arrange(tasks) {
			if g.Batch {
				fmt.Fprintf(w, "  %s\n    %s\n", g.Heading(), g.Names())
				continue
			}
			t := g.Tasks[0]
			status, text := progress.StatusName(t.Status), t.Detail
			if t.Err != nil {
				text = t.Err.Error()
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\n", t.Name, status, text)
		}
	}
	return w.Flush()
}

// runWatch runs "videoencoder watch [GOAL]": the goal named, or the
// newest live one.
func runWatch(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("videoencoder watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tuiFlag := fs.String("tui", "auto", `show progress in a terminal UI: "auto" when stderr is a terminal, "on" or "off"`)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := clientFor()
	if err != nil {
		return err
	}
	id := fs.Arg(0)
	if id == "" {
		var gs []api.GoalSummary
		if _, err := c.Do(ctx, http.MethodGet, api.PathGoals+"?state=live", nil, &gs); err != nil {
			return err
		}
		if len(gs) == 0 {
			return errors.New("no live goals")
		}
		id = gs[0].ID
	}
	useTUI := *tuiFlag == "on" || (*tuiFlag == "auto" && tui.Available(os.Stderr))
	return watchGoal(ctx, c, id, stderr, useTUI)
}

// runCancel runs "videoencoder cancel GOAL".
func runCancel(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("videoencoder cancel", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: videoencoder cancel GOAL")
	}
	c, err := clientFor()
	if err != nil {
		return err
	}
	var g api.Goal
	if _, err := c.Do(ctx, http.MethodPost, api.PathGoals+"/"+fs.Arg(0)+"/cancel", nil, &g); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Goal %s: %s\n", g.ID, g.State)
	return nil
}
