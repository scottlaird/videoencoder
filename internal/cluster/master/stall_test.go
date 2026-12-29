package master

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
)

// A task that stops getting further is flagged, and its worker gets
// nothing new until it moves again. The task itself is left running.
func TestStalledTask(t *testing.T) {
	c := newTestCluster(t, func(m *Master) { m.stallAfter = 150 * time.Millisecond })
	media := c.media()
	var ran atomic.Int32
	resume, release := make(chan struct{}), make(chan struct{})
	exec := func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		ran.Add(1)
		if !strings.Contains(strings.Join(argv, " "), "wedged") {
			return writeOutputs(argv)
		}
		progress(ffmpeg.Progress{Encoded: time.Second, Total: time.Minute, Elapsed: time.Second})
		<-resume
		for i := 2; ; i++ {
			progress(ffmpeg.Progress{Encoded: time.Duration(i) * time.Second, Total: time.Minute, Elapsed: time.Second})
			select {
			case <-release:
				return writeOutputs(argv)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	c.startWorker("render1", exec, 20*time.Millisecond)
	_, wedged := c.startRun(encodeCommand(t, media, "wedged", "libx264"))
	waitFor(t, "the task to stall", func() bool { return c.worker("render1").State == api.WorkerStalled })
	if r := c.m.Running(); len(r) != 1 || r[0].Progress.Stalled < c.m.stallAfter {
		t.Errorf("running = %+v, want one task stalled for at least %v", r, c.m.stallAfter)
	}

	_, next := c.startRun(encodeCommand(t, media, "next", "libx264"))
	waitFor(t, "the next task to queue", func() bool { return c.m.Queued() == 1 })
	time.Sleep(2 * c.m.poll)
	if got := ran.Load(); got != 1 {
		t.Fatalf("ran %d tasks with one stalled, want 1", got)
	}

	close(resume)
	if err := <-next; err != nil {
		t.Fatal(err)
	}
	if s := c.worker("render1").State; s != api.WorkerReady {
		t.Errorf("once the task moved, state = %q, want ready", s)
	}
	close(release)
	if err := <-wedged; err != nil {
		t.Fatal(err)
	}
}

// Work a stalled worker would have been preferred for goes to another.
func TestStalledWorkerIsPassedOver(t *testing.T) {
	c := newTestCluster(t, func(m *Master) { m.stallAfter = 100 * time.Millisecond })
	media := c.media()
	var ran, other atomic.Int32
	release := make(chan struct{})
	c.startWorker("render1", heldFFmpeg(&ran, release), 20*time.Millisecond)
	_, first := c.startRun(encodeCommand(t, media, "a", "libx264"))
	waitFor(t, "a stall", func() bool { return c.worker("render1").State == api.WorkerStalled })
	c.startWorker("render2", fakeFFmpeg(&other), 20*time.Millisecond)
	_, second := c.startRun(encodeCommand(t, media, "b", "libx264"))
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if ran.Load() != 1 || other.Load() != 1 {
		t.Errorf("render1 ran %d and render2 %d, want 1 each", ran.Load(), other.Load())
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if s := c.worker("render1").State; s != api.WorkerReady {
		t.Errorf("once the stalled task ended, state = %q, want ready", s)
	}
}
