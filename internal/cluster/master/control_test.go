package master

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
	"github.com/scottlaird/videoencoder/internal/cluster/worker"
	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
)

// admin is a client for controlling workers.
func (c *testCluster) admin() *api.Client {
	return c.client(c.issue(pki.Identity{Role: pki.RoleClient, Name: "studio"}))
}

func (c *testCluster) control(t *testing.T, name, action string, body any) api.Worker {
	t.Helper()
	var w api.Worker
	if _, err := c.admin().Do(context.Background(), http.MethodPost, api.PathWorkers+"/"+name+"/"+action, body, &w); err != nil {
		t.Fatalf("%s %s: %v", action, name, err)
	}
	return w
}

func (c *testCluster) worker(name string) api.Worker {
	for _, w := range c.m.Workers() {
		if w.Name == name {
			return w
		}
	}
	return api.Worker{}
}

// A paused worker takes no work until it's resumed, and stays paused
// across a master restart.
func TestPauseAndResume(t *testing.T) {
	settings := filepath.Join(t.TempDir(), SettingsFile)
	c := newTestCluster(t, func(m *Master) { m.LoadSettings(settings) })
	media := c.media()
	var ran atomic.Int32
	c.startWorker("render1", fakeFFmpeg(&ran), 20*time.Millisecond)
	if w := c.control(t, "render1", "pause", nil); w.State != api.WorkerPaused {
		t.Errorf("after pause, state = %q", w.State)
	}
	argv, _ := command(t, media, "m")
	_, done := c.startRun(argv)
	time.Sleep(3 * c.m.poll)
	if ran.Load() != 0 {
		t.Fatal("a paused worker took a task")
	}

	c.restart(func(m *Master) { m.LoadSettings(settings) })
	waitFor(t, "render1 to say hello again", func() bool { return c.worker("render1").Connected })
	if s := c.worker("render1").State; s != api.WorkerPaused {
		t.Errorf("after a master restart, state = %q, want paused", s)
	}
	_, done = c.startRun(argv)
	c.control(t, "render1", "resume", nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ran.Load() != 1 {
		t.Errorf("ran %d times, want 1", ran.Load())
	}
	data, _ := os.ReadFile(settings)
	if string(data) != "{}\n" {
		t.Errorf("after resume, %s = %q, want nothing saved", SettingsFile, data)
	}
}

// A draining worker finishes what it's running, takes nothing more,
// and is back in service once it restarts.
func TestDrain(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var ran atomic.Int32
	release := make(chan struct{})
	stop := c.startWorker("render1", heldFFmpeg(&ran, release), 20*time.Millisecond)
	first := encodeCommand(t, media, "a", "libx264")
	_, done1 := c.startRun(first)
	waitFor(t, "the first task to start", func() bool { return ran.Load() == 1 })
	if w := c.control(t, "render1", "drain", nil); w.State != api.WorkerDraining {
		t.Errorf("draining with a task running: state = %q", w.State)
	}
	second := encodeCommand(t, media, "b", "libx264")
	_, done2 := c.startRun(second)
	close(release)
	if err := <-done1; err != nil {
		t.Fatal(err)
	}
	waitFor(t, "render1 to be drained", func() bool { return c.worker("render1").State == api.WorkerDrained })
	time.Sleep(3 * c.m.poll)
	if ran.Load() != 1 {
		t.Fatal("a draining worker took a new task")
	}
	// Restarted, as after the reboot it was drained for.
	stop()
	var again atomic.Int32
	c.startWorker("render1", fakeFFmpeg(&again), 20*time.Millisecond)
	if err := <-done2; err != nil {
		t.Fatal(err)
	}
	if s := c.worker("render1").State; s != api.WorkerReady {
		t.Errorf("after restarting, state = %q", s)
	}
}

// A cost set without --save lasts until the worker restarts;
// a saved one outlasts that.
func TestSetCost(t *testing.T) {
	c := newTestCluster(t, func(m *Master) { m.LoadSettings(filepath.Join(t.TempDir(), SettingsFile)) })
	var ran atomic.Int32
	stop := c.startWorker("render1", fakeFFmpeg(&ran), 20*time.Millisecond)
	if w := c.control(t, "render1", "cost", api.CostRequest{Cost: 3}); w.Cost != 3 {
		t.Errorf("cost = %g, want 3", w.Cost)
	}
	stop()
	stop = c.startWorker("render1", fakeFFmpeg(&ran), 20*time.Millisecond)
	if got := c.worker("render1").Cost; got != 1 {
		t.Errorf("after a restart, unsaved cost = %g, want worker.yaml's 1", got)
	}
	c.control(t, "render1", "cost", api.CostRequest{Cost: 2.5, Save: true})
	stop()
	c.startWorker("render1", fakeFFmpeg(&ran), 20*time.Millisecond)
	if got := c.worker("render1").Cost; got != 2.5 {
		t.Errorf("after a restart, saved cost = %g, want 2.5", got)
	}
	if _, err := c.admin().Do(context.Background(), http.MethodPost, api.PathWorkers+"/render1/cost", api.CostRequest{Cost: -1}, nil); err == nil {
		t.Error("a negative cost was accepted")
	}
}

// A bounced task stops on its worker and runs on another, without
// counting as a failure.
func TestBounce(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var ran1, ran2 atomic.Int32
	stopped := make(chan struct{})
	c.startWorker("render1", func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		ran1.Add(1)
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}, 20*time.Millisecond)
	argv, final := command(t, media, "m")
	_, done := c.startRun(argv)
	waitFor(t, "the task to start on render1", func() bool { return ran1.Load() == 1 })
	c.startWorker("render2", fakeFFmpeg(&ran2), 20*time.Millisecond)

	var r api.BounceReply
	if _, err := c.admin().Do(context.Background(), http.MethodPost, api.PathWorkers+"/render1/bounce", nil, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Bounced) != 1 {
		t.Errorf("bounced %v, want one lease", r.Bounced)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("render1 didn't stop the bounced task")
	}
	if ran1.Load() != 1 || ran2.Load() != 1 {
		t.Errorf("render1 ran %d and render2 %d, want 1 each", ran1.Load(), ran2.Load())
	}
	if _, err := os.Stat(final); err != nil {
		t.Error(err)
	}
	if w := c.worker("render1"); w.Failed != 0 {
		t.Errorf("render1 shows %d failures, want 0", w.Failed)
	}
	if _, err := c.admin().Do(context.Background(), http.MethodPost, api.PathTasks+"nope/bounce", nil, nil); err == nil {
		t.Error("bouncing an unknown lease succeeded")
	}
}

// A hardware encoder that fails to start takes its device out of use,
// and the task runs again on the worker's other device.
func TestDeviceFailureQuarantines(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var mu atomicDevices
	c.startWorker("arc", func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		dev := argv[slices.Index(argv, "-qsv_device")+1]
		mu.add(dev)
		if dev == "/dev/dri/renderD128" {
			io.WriteString(stderr, "[hevc_qsv @ 0x1] Error initializing an internal MFX session: unsupported (-3)\n")
			return &exitError{}
		}
		return writeOutputs(argv)
	}, 20*time.Millisecond, withCaps(api.Caps{
		Encoders: []string{"hevc_qsv"},
		Devices:  []api.Device{{Kind: "qsv", Path: "/dev/dri/renderD128", Sessions: 2}, {Kind: "qsv", Path: "/dev/dri/renderD129", Sessions: 1}},
	}), func(w *worker.Worker) { w.QuarantineFor = time.Hour })
	r := &Runner{M: c.m, Tag: "m"}
	argv := encodeCommand(t, media, "q", "hevc_qsv", "-qsv_device", "{device}")
	if err := r.Run(context.Background(), argv); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if got := mu.list(); !slices.Equal(got, []string{"/dev/dri/renderD128", "/dev/dri/renderD129"}) {
		t.Errorf("devices tried = %v, want renderD128 then renderD129", got)
	}
	waitFor(t, "the master to hear of the quarantine", func() bool {
		q := c.worker("arc").Quarantined
		return len(q) == 1 && q[0].Path == "/dev/dri/renderD128"
	})
	// The next task goes straight to the good device.
	argv2 := encodeCommand(t, media, "q2", "hevc_qsv", "-qsv_device", "{device}")
	if err := r.Run(context.Background(), argv2); err != nil {
		t.Fatal(err)
	}
	if got := mu.list(); got[len(got)-1] != "/dev/dri/renderD129" {
		t.Errorf("the next task used %s", got[len(got)-1])
	}
}

// atomicDevices records the devices tasks used.
type atomicDevices struct {
	mu   sync.Mutex
	devs []string
}

func (a *atomicDevices) add(d string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.devs = append(a.devs, d)
}

func (a *atomicDevices) list() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.devs)
}

// exitError stands in for ffmpeg exiting with an error.
type exitError struct{}

func (*exitError) Error() string { return "exit status 1" }

// A worker that finds a new encoder when it checks again tells the
// master, which can then send it tasks for it.
func TestRecheckReachesMaster(t *testing.T) {
	c := newTestCluster(t)
	var ran atomic.Int32
	var checks atomic.Int32
	c.startWorker("render1", fakeFFmpeg(&ran), 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"libx264"}}), func(w *worker.Worker) {
		w.RecheckEvery = 50 * time.Millisecond
		w.Recheck = func(ctx context.Context) ([]string, []api.Device, error) {
			checks.Add(1)
			return []string{"hevc_qsv", "libx264"}, []api.Device{{Kind: "qsv", Sessions: 2}}, nil
		}
	})
	waitFor(t, "the master to learn of QSV", func() bool {
		return slices.Contains(c.worker("render1").Caps.Encoders, "hevc_qsv")
	})
}

// A worker that says hello again without restarting, here because its
// encoders changed, stays drained and keeps its unsaved cost. Only a
// restart ends those.
func TestHelloWithoutRestart(t *testing.T) {
	c := newTestCluster(t)
	var ran atomic.Int32
	var fixed atomic.Bool
	stop := c.startWorker("render1", fakeFFmpeg(&ran), 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"libx264"}}), func(w *worker.Worker) {
		w.RecheckEvery = 20 * time.Millisecond
		w.Recheck = func(ctx context.Context) ([]string, []api.Device, error) {
			if fixed.Load() {
				return []string{"hevc_qsv", "libx264"}, []api.Device{{Kind: "qsv", Sessions: 2}}, nil
			}
			return []string{"libx264"}, nil, nil
		}
	})
	c.control(t, "render1", "cost", api.CostRequest{Cost: 3})
	if w := c.control(t, "render1", "drain", nil); w.State != api.WorkerDrained {
		t.Fatalf("after drain, state = %q, want %q", w.State, api.WorkerDrained)
	}
	fixed.Store(true)
	waitFor(t, "the master to learn of QSV", func() bool {
		return slices.Contains(c.worker("render1").Caps.Encoders, "hevc_qsv")
	})
	if w := c.worker("render1"); w.State != api.WorkerDrained || w.Cost != 3 {
		t.Errorf("after another hello, state = %q and cost = %g, want %q and 3", w.State, w.Cost, api.WorkerDrained)
	}

	stop()
	c.startWorker("render1", fakeFFmpeg(&ran), 20*time.Millisecond)
	if w := c.worker("render1"); w.State != api.WorkerReady || w.Cost != 1 {
		t.Errorf("after a restart, state = %q and cost = %g, want %q and 1", w.State, w.Cost, api.WorkerReady)
	}
}

// A worker offers a root only while its directory has something in it,
// and tells the master when a share is mounted there.
func TestUnmountedRoot(t *testing.T) {
	c := newTestCluster(t)
	empty := filepath.Join(t.TempDir(), "photography")
	os.MkdirAll(empty, 0o755)
	var ran atomic.Int32
	c.startWorker("render1", fakeFFmpeg(&ran), 20*time.Millisecond, func(w *worker.Worker) {
		w.Paths = config.Paths{"photography": empty, "gone": filepath.Join(empty, "nope")}
		w.RootsEvery = 20 * time.Millisecond
	})
	if roots := c.worker("render1").Roots; len(roots) != 0 {
		t.Errorf("roots offered = %v, want none: one is empty and one is missing", roots)
	}
	os.WriteFile(filepath.Join(empty, "Videos"), nil, 0o644)
	waitFor(t, "the master to hear of the mounted root", func() bool {
		return slices.Equal(c.worker("render1").Roots, []string{"photography"})
	})
}
