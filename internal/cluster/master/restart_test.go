package master

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/worker"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
)

// heldFFmpeg is a fake ffmpeg that waits for release (or for its
// context) before writing its outputs. It counts its runs.
func heldFFmpeg(ran *atomic.Int32, release <-chan struct{}) worker.ExecFunc {
	return func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		ran.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return writeOutputs(argv)
	}
}

// startRun runs argv through a Runner on the current master, in the
// background.
func (c *testCluster) startRun(argv []string) (cancel func(), done <-chan error) {
	ctx, stop := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	r := &Runner{M: c.m, Tag: "m"}
	go func() { ch <- r.Run(ctx, argv) }()
	return stop, ch
}

func (c *testCluster) leaseCount(pred func(*leaseState) bool) int {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	n := 0
	for _, ls := range c.m.leases {
		if pred(ls) {
			n++
		}
	}
	return n
}

// A task still running when the master restarts is adopted by the
// goal that asks for it again, not run twice.
func TestAdoptRunningTask(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var ran atomic.Int32
	release := make(chan struct{})
	c.startWorker("render1", heldFFmpeg(&ran, release), 20*time.Millisecond)
	argv, final := command(t, media, "m")
	stopOld, _ := c.startRun(argv)
	defer stopOld()
	waitFor(t, "the task to start", func() bool { return ran.Load() == 1 })

	c.restart()
	waitFor(t, "the worker to report its running lease", func() bool {
		return c.leaseCount(func(ls *leaseState) bool { return ls.task == nil && ls.current }) == 1
	})
	// The resumed goal asks for the same task.
	_, done := c.startRun(argv)
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Run() after the restart = %v", err)
	}
	if ran.Load() != 1 {
		t.Errorf("ffmpeg ran %d times, want 1", ran.Load())
	}
	if data, err := os.ReadFile(final); err != nil || !strings.Contains(string(data), "partial-render1-") {
		t.Errorf("output = %q, %v", data, err)
	}
}

// A task that finishes while the master is down is reported once a new
// master knows the lease, and its output is used when a goal asks.
func TestAdoptTaskFinishedWhileAway(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var ran atomic.Int32
	release := make(chan struct{})
	c.startWorker("render1", heldFFmpeg(&ran, release), 20*time.Millisecond)
	argv, final := command(t, media, "m")
	stopOld, _ := c.startRun(argv)
	defer stopOld()
	waitFor(t, "the task to start", func() bool { return ran.Load() == 1 })

	c.stop()
	close(release) // it finishes with no master to tell
	c.start(c.addr)
	waitFor(t, "the finished orphan", func() bool {
		return c.leaseCount(func(ls *leaseState) bool { return ls.task == nil && ls.succeeded }) == 1
	})
	_, done := c.startRun(argv)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the finished task wasn't adopted")
	}
	if ran.Load() != 1 {
		t.Errorf("ffmpeg ran %d times, want 1", ran.Load())
	}
	if _, err := os.Stat(final); err != nil {
		t.Error(err)
	}
}

// While a restarted master waits for workers to come back, it hands out
// no new work, so a queued task goes to the worker already running it,
// not to an idle one.
func TestGraceKeepsTaskForItsWorker(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var ran, idleRan atomic.Int32
	release := make(chan struct{})
	c.startWorker("render1", heldFFmpeg(&ran, release), 20*time.Millisecond)
	argv, _ := command(t, media, "m")
	stopOld, _ := c.startRun(argv)
	defer stopOld()
	waitFor(t, "the task to start", func() bool { return ran.Load() == 1 })

	c.stop()
	c.start(c.addr, func(m *Master) { m.AdoptGrace = 2 * time.Second })
	// The goal resumes before the worker is back, and an idle worker
	// is waiting.
	_, done := c.startRun(argv)
	c.startWorker("idle", fakeFFmpeg(&idleRan), 20*time.Millisecond)
	waitFor(t, "render1's lease to be adopted", func() bool {
		return c.leaseCount(func(ls *leaseState) bool { return ls.worker == "render1" && ls.task != nil && ls.current }) == 1
	})
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if ran.Load() != 1 || idleRan.Load() != 0 {
		t.Errorf("render1 ran %d times and idle %d, want 1 and 0", ran.Load(), idleRan.Load())
	}
}

// An orphan no goal claims is stopped, and its partials removed.
func TestUnclaimedOrphanStops(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var ran atomic.Int32
	c.startWorker("render1", func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		ran.Add(1)
		writeOutputs(argv)
		<-ctx.Done()
		return ctx.Err()
	}, 20*time.Millisecond)
	argv, _ := command(t, media, "m")
	stopOld, _ := c.startRun(argv)
	defer stopOld()
	waitFor(t, "the task to start", func() bool { return ran.Load() == 1 })

	c.restart(func(m *Master) { m.adoptWait = 300 * time.Millisecond })
	waitFor(t, "the orphan to be stopped and its partial removed", func() bool {
		left, _ := filepath.Glob(filepath.Join(media, "out", "*.partial-*"))
		return len(left) == 0 && c.leaseCount(func(ls *leaseState) bool { return ls.current }) == 0
	})
}

// A worker that restarts says hello with no leases, and its old lease's
// task is requeued at once rather than after the lease expires.
func TestWorkerRestartRequeues(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var ran atomic.Int32
	release := make(chan struct{})
	kill := c.startWorker("render1", heldFFmpeg(&ran, release), 20*time.Millisecond)
	argv, _ := command(t, media, "m")
	_, done := c.startRun(argv)
	waitFor(t, "the task to start", func() bool { return ran.Load() == 1 })

	// The same worker, restarted: the old process dies, and a new one
	// starts with nothing running.
	kill()
	c.m.mu.Lock()
	var lease string
	for id, ls := range c.m.leases {
		if ls.current {
			lease = id
		}
	}
	c.m.mu.Unlock()
	var again atomic.Int32
	c.startWorker("render1", fakeFFmpeg(&again), 20*time.Millisecond)
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if again.Load() != 1 {
		t.Errorf("the restarted worker ran it %d times, want 1", again.Load())
	}
	c.m.mu.Lock()
	ls := c.m.leases[lease]
	c.m.mu.Unlock()
	if ls == nil || ls.current {
		t.Errorf("old lease = %+v, want ended", ls)
	}
	close(release)
}
