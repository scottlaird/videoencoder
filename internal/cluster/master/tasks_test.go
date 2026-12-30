package master

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
	"github.com/scottlaird/videoencoder/internal/cluster/worker"
	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
	"github.com/scottlaird/videoencoder/internal/state"
)

// media is a shared tree, mapped as root "media" by the master and
// every worker, as if they all mounted it.
func (c *testCluster) media() string {
	dir := filepath.Join(c.dir, "media")
	os.MkdirAll(dir, 0o755)
	// Something in it, as in a mounted tree, so workers offer it.
	os.WriteFile(filepath.Join(dir, ".tree"), nil, 0o644)
	c.m.Paths = config.Paths{"media": dir}
	return dir
}

// startWorker runs a worker named name that runs commands with exec,
// and returns a function that stops it, as killing it would.
// testBudget is a test worker's budget unless it sets its own.
var testBudget = api.Resources{Threads: 16, MemoryGB: 16}

func (c *testCluster) startWorker(name string, exec worker.ExecFunc, hbEvery time.Duration, configure ...func(*worker.Worker)) (stop func()) {
	c.t.Helper()
	own := c.issue(pki.Identity{Role: pki.RoleWorker, Name: name})
	w := &worker.Worker{
		Client: c.client(own), Own: own, Version: "v1", Facts: map[string]string{},
		Paths: c.m.Paths, Tools: map[string]string{"ffmpeg": "ffmpeg"},
		Exec: exec, HeartbeatEvery: hbEvery,
		// A fixed budget, not the host's, so tests behave alike on a
		// 4-CPU CI runner and a big desktop.
		Caps: api.Caps{Budget: testBudget},
	}
	for _, f := range configure {
		f(w)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	c.t.Cleanup(stop)
	waitFor(c.t, name+" to connect", func() bool {
		c.m.mu.Lock()
		defer c.m.mu.Unlock()
		wk := c.m.workers[name]
		return wk != nil && wk.polling > 0
	})
	return stop
}

// writeOutputs is a fake ffmpeg: it writes each partial output.
func writeOutputs(argv []string) error {
	for _, a := range argv {
		if strings.Contains(a, ".partial-") {
			if err := os.WriteFile(a, []byte("encoded by "+a), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func fakeFFmpeg(ran *atomic.Int32) worker.ExecFunc {
	return func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		if ran != nil {
			ran.Add(1)
		}
		if argv[0] != "ffmpeg" {
			return fmt.Errorf("ran %q", argv[0])
		}
		progress(ffmpeg.Progress{Encoded: total / 2, Total: total, Frames: 150, Elapsed: time.Second})
		time.Sleep(100 * time.Millisecond) // long enough for a heartbeat
		return writeOutputs(argv)
	}
}

func failingFFmpeg(ran *atomic.Int32) worker.ExecFunc {
	return func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		ran.Add(1)
		fmt.Fprintln(stderr, "Unrecognized option 'bogus'")
		return errors.New("exit status 8")
	}
}

// command is an ffmpeg command as a Batch would run it: a source in
// media and a partial output with the runner's tag.
func command(t *testing.T, media, tag string) (argv []string, final string) {
	t.Helper()
	src := filepath.Join(media, "src.mov")
	if err := os.WriteFile(src, []byte("source"), 0o644); err != nil {
		t.Fatal(err)
	}
	final = filepath.Join(media, "out", "foo.h264-1080.abc.partial-"+tag+".mp4")
	os.MkdirAll(filepath.Dir(final), 0o755)
	return []string{"ffmpeg", "-y", "-i", src, "-c:v", "libx264", final}, final
}

func TestRunnerRunsOnWorker(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	c.startWorker("render1", fakeFFmpeg(nil), 20*time.Millisecond)
	r := &Runner{M: c.m, Tag: "master-1"}
	argv, final := command(t, media, "master-1")

	var mu sync.Mutex
	var reports []ffmpeg.Progress
	err := r.RunProgress(context.Background(), argv, 10*time.Second, func(p ffmpeg.Progress) {
		mu.Lock()
		reports = append(reports, p)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("RunProgress() = %v", err)
	}
	data, err := os.ReadFile(final)
	if err != nil {
		t.Fatalf("the batch's partial isn't there: %v", err)
	}
	// The worker wrote its own attempt's partial, which the master
	// renamed.
	if got := string(data); !strings.Contains(got, ".partial-render1-") {
		t.Errorf("output = %q, want one written to the attempt's partial", got)
	}
	if left, _ := filepath.Glob(filepath.Join(media, "out", "*render1*")); len(left) != 0 {
		t.Errorf("attempt partials left behind: %v", left)
	}
	mu.Lock()
	// Waiting for a worker, then on render1, then ffmpeg's report.
	i := slices.IndexFunc(reports, func(p ffmpeg.Progress) bool { return p.Encoded > 0 })
	if len(reports) < 3 || !reports[0].Waiting || reports[1].Worker != "render1" || reports[1].Waiting || i < 0 ||
		reports[i].Total != 10*time.Second || reports[i].Encoded != 5*time.Second || reports[i].Worker != "render1" || reports[i].Frames != 150 {
		t.Errorf("progress = %+v", reports)
	}
	mu.Unlock()
	if ws := c.m.Workers(); len(ws) != 1 || ws[0].Finished != 1 || len(ws[0].Tasks) != 0 {
		t.Errorf("Workers() = %+v", ws)
	}
}

func TestRunnerKeepsOtherToolsLocal(t *testing.T) {
	c := newTestCluster(t)
	c.media()
	var local []string
	r := &Runner{M: c.m, Local: runnerFunc(func(ctx context.Context, argv []string) error {
		local = argv
		return nil
	})}
	if err := r.Run(context.Background(), []string{"packager", "in=x"}); err != nil || len(local) != 2 {
		t.Errorf("Run(packager) = %v, ran locally: %v", err, local)
	}
}

type runnerFunc func(ctx context.Context, argv []string) error

func (f runnerFunc) Run(ctx context.Context, argv []string) error { return f(ctx, argv) }

func TestRunnerRefusesUnmappedPaths(t *testing.T) {
	c := newTestCluster(t)
	c.media()
	r := &Runner{M: c.m, Tag: "t"}
	err := r.Run(context.Background(), []string{"ffmpeg", "-i", "/elsewhere/src.mov", "/elsewhere/out.partial-t.mp4"})
	if err == nil || !strings.Contains(err.Error(), "logical root") {
		t.Errorf("Run() = %v, want an error about logical roots", err)
	}
}

func TestFailureMovesToAnotherWorker(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var bad, good atomic.Int32
	running, proceed := make(chan struct{}), make(chan struct{})
	fail := failingFFmpeg(&bad)
	// bad holds its first attempt until good is up, then fails it.
	c.startWorker("bad", func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		if bad.Load() == 0 {
			close(running)
			<-proceed
		}
		return fail(ctx, argv, total, progress, stderr)
	}, 20*time.Millisecond)
	r := &Runner{M: c.m, Tag: "m"}
	argv, final := command(t, media, "m")
	done := make(chan error, 1)
	go func() { done <- r.Run(context.Background(), argv) }()
	<-running
	c.startWorker("good", fakeFFmpeg(&good), 20*time.Millisecond)
	close(proceed)
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if _, err := os.Stat(final); err != nil {
		t.Error(err)
	}
	if bad.Load() != 1 || good.Load() != 1 {
		t.Errorf("bad ran %d times and good %d, want 1 each", bad.Load(), good.Load())
	}
}

func TestFailsAfterThreeAttempts(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var ran atomic.Int32
	c.startWorker("bad", failingFFmpeg(&ran), 20*time.Millisecond)
	r := &Runner{M: c.m, Tag: "m"}
	argv, _ := command(t, media, "m")
	err := r.Run(context.Background(), argv)
	var te *TaskError
	if !errors.As(err, &te) || !strings.Contains(te.Detail, "Unrecognized option") {
		t.Fatalf("Run() = %v, want a TaskError with stderr", err)
	}
	if ran.Load() != maxAttempts {
		t.Errorf("ran %d times, want %d", ran.Load(), maxAttempts)
	}
}

func TestCancelStopsTheWorker(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	started, stopped := make(chan struct{}), make(chan struct{})
	c.startWorker("render1", func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		writeOutputs(argv)
		close(started)
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}, 20*time.Millisecond)
	r := &Runner{M: c.m, Tag: "m"}
	argv, _ := command(t, media, "m")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, argv) }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run() = %v, want context.Canceled", err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker never stopped the task")
	}
	waitFor(t, "the worker to remove its partial", func() bool {
		left, _ := filepath.Glob(filepath.Join(media, "out", "*.partial-*"))
		return len(left) == 0
	})
}

func TestExpiredLeaseIsRequeued(t *testing.T) {
	c := newTestCluster(t, func(m *Master) { m.ttl = 300 * time.Millisecond })
	media := c.media()
	release := make(chan struct{})
	var slowRan atomic.Int32
	// slow never heartbeats while it runs, as if cut off from the
	// master, then finishes after the task has gone elsewhere.
	c.startWorker("slow", func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		slowRan.Add(1)
		<-release
		return writeOutputs(argv)
	}, time.Hour)
	r := &Runner{M: c.m, Tag: "m"}
	argv, final := command(t, media, "m")
	done := make(chan error, 1)
	go func() { done <- r.Run(context.Background(), argv) }()
	waitFor(t, "slow to start", func() bool { return slowRan.Load() == 1 })
	c.startWorker("fast", fakeFFmpeg(nil), 20*time.Millisecond)
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v", err)
	}
	data, _ := os.ReadFile(final)
	if !strings.Contains(string(data), "partial-fast-") {
		t.Errorf("output = %q, want fast's", data)
	}
	// slow finishes late; the master discards its output.
	close(release)
	waitFor(t, "slow's duplicate to be discarded", func() bool {
		left, _ := filepath.Glob(filepath.Join(media, "out", "*partial-slow-*"))
		return len(left) == 0 && slowDone(c)
	})
	if data2, _ := os.ReadFile(final); string(data2) != string(data) {
		t.Error("the late duplicate replaced the winner's output")
	}
}

// slowDone reports whether slow's lease has been reported.
func slowDone(c *testCluster) bool {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	for _, ls := range c.m.leases {
		if ls.worker == "slow" && !ls.reported {
			return false
		}
	}
	return true
}

func TestTasksGoOnlyToWorkersWithTheirRoots(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	c.m.Paths["other"] = filepath.Join(c.dir, "other")
	// This worker maps only "other".
	own := c.issue(pki.Identity{Role: pki.RoleWorker, Name: "elsewhere"})
	var ran atomic.Int32
	w := &worker.Worker{Client: c.client(own), Own: own, Paths: config.Paths{"other": filepath.Join(c.dir, "other")},
		Tools: map[string]string{"ffmpeg": "ffmpeg"}, Exec: fakeFFmpeg(&ran)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	waitFor(t, "the worker to connect", func() bool { return len(c.m.Workers()) == 1 })

	r := &Runner{M: c.m, Tag: "m"}
	argv, _ := command(t, media, "m")
	runCtx, stop := context.WithTimeout(context.Background(), 2*c.m.poll)
	defer stop()
	if err := r.Run(runCtx, argv); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Run() = %v, want it still waiting", err)
	}
	if ran.Load() != 0 {
		t.Error("a worker without the task's root ran it")
	}
}

func TestInputCheck(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var ran atomic.Int32
	c.startWorker("render1", fakeFFmpeg(&ran), 20*time.Millisecond)
	argv, _ := command(t, media, "m")
	spec, _, err := (&Runner{M: c.m, Tag: "m"}).task(context.Background(), argv[1:], 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Inputs) != 1 || spec.Inputs[0].Path != "{{root:media}}/src.mov" {
		t.Fatalf("inputs = %+v", spec.Inputs)
	}
	spec.Inputs[0].Size++ // as if the worker saw another file
	_, err = c.m.RunTask(context.Background(), "x", spec, nil)
	if err == nil || !strings.Contains(err.Error(), "stale mount") {
		t.Errorf("RunTask() = %v, want an input failure", err)
	}
	if ran.Load() != 0 {
		t.Error("ffmpeg ran despite the input check")
	}
}

// A Batch run through the Runner ends as a local one does: outputs
// under their final names, recorded in the manifest.
func TestBatchOnWorker(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	c.startWorker("render1", fakeFFmpeg(nil), 20*time.Millisecond)
	src := filepath.Join(media, "src.mov")
	os.WriteFile(src, []byte("source"), 0o644)
	outdir := filepath.Join(media, "out")
	m, err := state.Load(outdir, "foo")
	if err != nil {
		t.Fatal(err)
	}
	base := []string{"ffmpeg", "-y", "-i", src}
	video := &ffmpeg.Job{Input: src, Output: filepath.Join(outdir, "foo.h264-1080.k1.mp4"), Base: base, Args: []string{"-c:v", "libx264"}, Slot: "main/h264-1080", Key: "k1", Source: "s", Tag: "m"}
	thumbs := &ffmpeg.Job{Input: src, Output: filepath.Join(outdir, "foo.thumbs.k2", "%d.jpg"), Base: base, Args: []string{"-vf", "fps=1"}, Slot: "thumbs", Key: "k2", Source: "s", Tag: "m"}
	b := &ffmpeg.Batch{Manifest: m}
	b.Add(video)
	b.Add(thumbs)
	if err := b.Run(context.Background(), &Runner{M: c.m, Tag: "m"}); err != nil {
		t.Fatalf("Batch.Run() = %v", err)
	}
	for _, p := range []string{video.Output, thumbs.Output} {
		if _, err := os.Stat(p); err != nil {
			t.Error(err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(outdir, "*partial*")); len(left) != 0 {
		t.Errorf("partials left: %v", left)
	}
	m2, _ := state.Load(outdir, "foo")
	if got := m2.Explain("main/h264-1080", "k1", "s", true); got != state.UpToDate {
		t.Errorf("manifest says %q, want up to date", got)
	}
}

func TestSweepPartials(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	for _, n := range []string{"a.partial-w1-x.mp4", "b.partial-w2-y.mp4", "c.mp4"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o644)
		os.Chtimes(filepath.Join(dir, n), old, old)
	}
	os.WriteFile(filepath.Join(dir, "d.partial-w3-z.mp4"), nil, 0o644) // still being written
	os.MkdirAll(filepath.Join(dir, "thumbs.k.partial-w1-x"), 0o755)
	os.Chtimes(filepath.Join(dir, "thumbs.k.partial-w1-x"), old, old)
	sweepPartials(dir, time.Now().Add(-partialMaxAge))
	var left []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if strings.Join(left, " ") != "c.mp4 d.partial-w3-z.mp4" {
		t.Errorf("left %v, want the finished file and the fresh partial", left)
	}
}
