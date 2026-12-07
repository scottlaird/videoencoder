package master

import (
	"context"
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
	"github.com/scottlaird/videoencoder/internal/cluster/worker"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
)

// withCaps sets a test worker's caps, keeping testBudget unless c
// has its own.
func withCaps(c api.Caps) func(*worker.Worker) {
	if c.Budget.Threads == 0 && c.Budget.MemoryGB == 0 {
		c.Budget = testBudget
	}
	return func(w *worker.Worker) { w.Caps = c }
}

// encodeCommand is command with its encoder and extra output options.
func encodeCommand(t *testing.T, media, name, encoder string, opts ...string) []string {
	t.Helper()
	src := filepath.Join(media, "src.mov")
	if _, err := os.Stat(src); err != nil {
		os.WriteFile(src, []byte("source"), 0o644)
	}
	out := filepath.Join(media, "out", name+".partial-m.mp4")
	os.MkdirAll(filepath.Dir(out), 0o755)
	argv := []string{"ffmpeg", "-y", "-i", src}
	argv = append(argv, opts...)
	return append(argv, "-c:v", encoder, out)
}

// recorder is a fake ffmpeg that records each command and how many ran
// at once, and holds each until release closes.
type recorder struct {
	mu       sync.Mutex
	argvs    [][]string
	running  int
	peak     int
	release  chan struct{}
	finished atomic.Int32
}

func (r *recorder) exec(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
	r.mu.Lock()
	r.argvs = append(r.argvs, argv)
	r.running++
	r.peak = max(r.peak, r.running)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.running--
		r.mu.Unlock()
		r.finished.Add(1)
	}()
	select {
	case <-r.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return writeOutputs(argv)
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.argvs)
}

func TestTasksGoToWorkersWithTheirEncoders(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	soft := &recorder{release: make(chan struct{})}
	hard := &recorder{release: make(chan struct{})}
	close(soft.release)
	close(hard.release)
	c.startWorker("cpu", soft.exec, 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"libx264", "libsvtav1"}}))
	c.startWorker("arc", hard.exec, 20*time.Millisecond, withCaps(api.Caps{
		Encoders: []string{"libx264", "hevc_qsv"},
		Devices:  []api.Device{{Kind: "qsv", Path: "/dev/dri/renderD129", Sessions: 2}},
	}))
	r := &Runner{M: c.m, Tag: "m"}
	qsv := encodeCommand(t, media, "a", "hevc_qsv", "-qsv_device", "{device}")
	if err := r.Run(context.Background(), qsv); err != nil {
		t.Fatalf("Run(hevc_qsv) = %v", err)
	}
	av1 := encodeCommand(t, media, "b", "libsvtav1")
	if err := r.Run(context.Background(), av1); err != nil {
		t.Fatalf("Run(libsvtav1) = %v", err)
	}
	if soft.count() != 1 || hard.count() != 1 {
		t.Fatalf("cpu ran %d and arc %d, want 1 each", soft.count(), hard.count())
	}
	if !slices.Contains(hard.argvs[0], "/dev/dri/renderD129") || slices.Contains(hard.argvs[0], "{device}") {
		t.Errorf("arc ran %v, want {device} replaced", hard.argvs[0])
	}
	if !slices.Contains(soft.argvs[0], "libsvtav1") {
		t.Errorf("cpu ran %v", soft.argvs[0])
	}
}

func TestWorkerRunsSeveralTasksWithinItsBudget(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	rec := &recorder{release: make(chan struct{})}
	// Each 480p x264 task needs about 2 + 4 threads: with half the
	// budget of slack, five fit in 20 + 10, not six.
	c.startWorker("render1", rec.exec, 20*time.Millisecond, withCaps(api.Caps{
		Encoders: []string{"libx264"}, Budget: api.Resources{Threads: 20, MemoryGB: 16},
	}))
	r := &Runner{M: c.m, Tag: "m"}
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := range 6 {
		argv := encodeCommand(t, media, "t"+string(rune('a'+i)), "libx264", "-vf", "scale=854:480")
		wg.Go(func() { errs <- r.Run(context.Background(), argv) })
	}
	waitFor(t, "five tasks to start", func() bool { return rec.count() >= 5 })
	time.Sleep(3 * c.m.poll) // the sixth doesn't fit
	if n := rec.count(); n != 5 {
		t.Errorf("%d tasks started with room for 5", n)
	}
	ws := c.m.Workers()
	if len(ws[0].Tasks) != 5 || ws[0].InUse.Threads != 30 {
		t.Errorf("worker shows %d tasks using %g threads, want 5 and 30", len(ws[0].Tasks), ws[0].InUse.Threads)
	}
	close(rec.release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if rec.peak != 5 {
		t.Errorf("peak concurrency %d, want 5", rec.peak)
	}
}

func TestBigTaskRunsOnAnIdleWorker(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	rec := &recorder{release: make(chan struct{})}
	close(rec.release)
	c.startWorker("small", rec.exec, 20*time.Millisecond, withCaps(api.Caps{
		Encoders: []string{"libsvtav1"}, Budget: api.Resources{Threads: 4, MemoryGB: 2},
	}))
	r := &Runner{M: c.m, Tag: "m"}
	big := encodeCommand(t, media, "big", "libsvtav1", "-vf", "scale=7680:4320")
	if err := r.Run(context.Background(), big); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if rec.count() != 1 {
		t.Errorf("ran %d times", rec.count())
	}
}

// An idle worker without the memory for a task leaves it for one that
// has, even while that one is busy.
func TestBigTaskWaitsForAWorkerWithTheMemory(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	small := &recorder{release: make(chan struct{})}
	close(small.release)
	big := &recorder{release: make(chan struct{})}
	c.startWorker("big", big.exec, 20*time.Millisecond, withCaps(api.Caps{
		Encoders: []string{"libsvtav1"}, Budget: api.Resources{Threads: 32, MemoryGB: 30},
	}))
	r := &Runner{M: c.m, Tag: "m"}
	var wg sync.WaitGroup
	// About 7 GB, which leaves big too little free for the 8K one.
	first := encodeCommand(t, media, "first", "libsvtav1", "-vf", "scale=3840:2160")
	wg.Go(func() { r.Run(context.Background(), first) })
	waitFor(t, "the first task on big", func() bool { return big.count() == 1 })
	c.startWorker("small", small.exec, 20*time.Millisecond, withCaps(api.Caps{
		Encoders: []string{"libsvtav1"}, Budget: api.Resources{Threads: 32, MemoryGB: 20},
	}))
	waitFor(t, "small to connect", func() bool {
		c.m.mu.Lock()
		defer c.m.mu.Unlock()
		_, ok := c.m.workers["small"]
		return ok
	})
	// About 25 GB: more than small's whole budget.
	eightK := encodeCommand(t, media, "8k", "libsvtav1", "-vf", "scale=7680:4320")
	wg.Go(func() { r.Run(context.Background(), eightK) })
	time.Sleep(5 * c.m.poll)
	if n := small.count(); n != 0 {
		t.Errorf("small ran %d tasks; want it to leave the 8K one for big", n)
	}
	close(big.release)
	waitFor(t, "the 8K task on big", func() bool { return big.count() == 2 })
	wg.Wait()
}

// A busy worker takes a task that goes past its thread budget by up to
// half of it, but no further.
func TestThreadSlack(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	rec := &recorder{release: make(chan struct{})}
	c.startWorker("w", rec.exec, 20*time.Millisecond, withCaps(api.Caps{
		Encoders: []string{"libsvtav1"}, Budget: api.Resources{Threads: 32, MemoryGB: 64},
	}))
	r := &Runner{M: c.m, Tag: "m"}
	var wg sync.WaitGroup
	// 23 threads, leaving 9 free; then two of 18 each. The first fits
	// with the slack (18 <= 9 + 16), the second doesn't (18 > -9 + 16).
	// Memory isn't what limits them: all three come to about 27 GB.
	for i, scale := range []string{"5120:2880", "3840:2160", "3840:2160"} {
		argv := encodeCommand(t, media, "t"+string(rune('a'+i)), "libsvtav1", "-vf", "scale="+scale)
		wg.Go(func() { r.Run(context.Background(), argv) })
		if i == 0 {
			waitFor(t, "the first task", func() bool { return rec.count() == 1 })
		}
	}
	waitFor(t, "a second task within the slack", func() bool { return rec.count() == 2 })
	time.Sleep(5 * c.m.poll)
	if n := rec.count(); n != 2 {
		t.Errorf("%d tasks running; want 2, the third past the slack", n)
	}
	close(rec.release)
	wg.Wait()
	if n := rec.count(); n != 3 {
		t.Errorf("%d tasks ran, want 3", n)
	}
}

func TestDeviceSessionsLimitConcurrency(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	rec := &recorder{release: make(chan struct{})}
	c.startWorker("arc", rec.exec, 20*time.Millisecond, withCaps(api.Caps{
		Encoders: []string{"hevc_qsv"},
		Devices:  []api.Device{{Kind: "qsv", Path: "/dev/dri/renderD128", Sessions: 1}, {Kind: "qsv", Path: "/dev/dri/renderD129", Sessions: 1}},
	}))
	r := &Runner{M: c.m, Tag: "m"}
	var wg sync.WaitGroup
	for i := range 3 {
		argv := encodeCommand(t, media, "q"+string(rune('a'+i)), "hevc_qsv", "-qsv_device", "{device}")
		wg.Go(func() { r.Run(context.Background(), argv) })
	}
	waitFor(t, "two tasks, one per device", func() bool { return rec.count() == 2 })
	time.Sleep(3 * c.m.poll)
	if rec.count() != 2 {
		t.Errorf("%d tasks started with two one-session devices", rec.count())
	}
	rec.mu.Lock()
	var devs []string
	for _, a := range rec.argvs {
		devs = append(devs, a[slices.Index(a, "-qsv_device")+1])
	}
	rec.mu.Unlock()
	slices.Sort(devs)
	if strings.Join(devs, " ") != "/dev/dri/renderD128 /dev/dri/renderD129" {
		t.Errorf("devices used = %v, want one task on each", devs)
	}
	close(rec.release)
	wg.Wait()
}
