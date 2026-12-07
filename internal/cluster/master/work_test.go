package master

import (
	"context"
	"io"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
	"github.com/scottlaird/videoencoder/internal/probe"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6*max(1, math.Abs(b)) }

func TestWorkOf(t *testing.T) {
	// A minute of 4K30: two outputs and a poster.
	src := source{width: 3840, height: 2160, frames: 1800}
	args := []string{"-i", "in.mov",
		"-vf", "scale=-2:1080", "-c:v", "libx264", "a.partial",
		"-c:v", "hevc_qsv", "b.partial",
		"-frames:v", "1", "-c:v", "libwebp", "c.partial"}
	w := workOf(args, func(a string) bool { return strings.HasSuffix(a, ".partial") }, src)
	mpx4K := 3840.0 * 2160 * 1800 / 1e6
	want := Work{
		"decode": mpx4K / 2000,
		"x264":   1080.0 * 1080 * 16 / 9 / 1e6 * 1800 / 300,
		"hw-qsv": mpx4K / hardwareSpeed,
		"other":  1,
	}
	if len(w) != len(want) {
		t.Fatalf("workOf() = %v, want %v", w, want)
	}
	for f, v := range want {
		if !near(w[f], v) {
			t.Errorf("work[%s] = %g, want %g", f, w[f], v)
		}
	}
}

func TestLearnSpeed(t *testing.T) {
	m := &Master{}
	w := &workerState{Worker: api.Worker{Name: "render1", Caps: api.Caps{Budget: api.Resources{Threads: 32}}}}
	if got := m.factorLocked(w, "x265"); got != 2 {
		t.Errorf("seed factor for 32 threads = %g, want 2", got)
	}
	if got := m.factorLocked(w, "hw-qsv"); got != 1 {
		t.Errorf("seed factor for hardware = %g, want 1", got)
	}
	// 600 typical seconds of x265 at 2× predicts 300; it took 100, so
	// it's 3× faster than thought: the first task sets the speed.
	work := Work{"x265": 600}
	m.learnSpeedLocked(w, work, 100*time.Second)
	if got := m.factorLocked(w, "x265"); !near(got, 6) {
		t.Errorf("after one task, factor = %g, want 6", got)
	}
	// Later ones move it halfway, geometrically: 600/6 = 100 s
	// predicted, 400 s taken, so 6 × (1/4)^½ = 3.
	m.learnSpeedLocked(w, work, 400*time.Second)
	if got := m.factorLocked(w, "x265"); !near(got, 3) {
		t.Errorf("after two tasks, factor = %g, want 3", got)
	}
	// A family absent from the task is untouched.
	if _, ok := m.learned.Speeds["render1"]["svtav1"]; ok {
		t.Error("learned a speed for svtav1 from an x265 task")
	}
}

func TestLearnedSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), LearnedFile)
	m := &Master{}
	if err := m.LoadLearned(path); err != nil {
		t.Fatal(err)
	}
	w := &workerState{Worker: api.Worker{Name: "render1"}}
	m.learnSpeedLocked(w, Work{"x264": 100}, 50*time.Second)
	again := &Master{}
	if err := again.LoadLearned(path); err != nil {
		t.Fatal(err)
	}
	if got := again.factorLocked(w, "x264"); !near(got, 2) {
		t.Errorf("factor after reloading = %g, want 2", got)
	}
}

// fakeProber says every input is a minute of 4K30.
type fakeProber struct{}

func (fakeProber) Probe(ctx context.Context, path string) (probe.VideoData, error) {
	return probe.VideoData{Width: 3840, Height: 2160, FPS: 30, Duration: time.Minute}, nil
}

// learnSpeeds sets workers' learned speeds.
func (c *testCluster) learnSpeeds(speeds map[string]map[string]float64) {
	c.m.mu.Lock()
	c.m.learned.Speeds = speeds
	c.m.mu.Unlock()
}

// runTasks runs n x264 tasks one after another, and returns which
// worker ran each.
func (c *testCluster) runTasks(t *testing.T, media string, n int, recs map[string]*recorder) []string {
	t.Helper()
	r := &Runner{M: c.m, Tag: "m", Prober: fakeProber{}}
	var ran []string
	for i := range n {
		before := map[string]int{}
		for name, rec := range recs {
			before[name] = rec.count()
		}
		argv := encodeCommand(t, media, "t"+string(rune('a'+i)), "libx264")
		if err := r.Run(context.Background(), argv); err != nil {
			t.Fatalf("Run() = %v", err)
		}
		for name, rec := range recs {
			if rec.count() > before[name] {
				ran = append(ran, name)
			}
		}
	}
	return ran
}

// Both workers ask for work at once; the task goes to the one that
// would finish it much sooner.
func TestTaskGoesToTheFasterWorker(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	recs := map[string]*recorder{}
	for _, name := range []string{"slow", "fast"} {
		recs[name] = &recorder{release: make(chan struct{})}
		close(recs[name].release)
		c.startWorker(name, recs[name].exec, 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"libx264"}}))
	}
	c.learnSpeeds(map[string]map[string]float64{"slow": {"x264": 0.5, "decode": 0.5}, "fast": {"x264": 4, "decode": 4}})
	if got := c.runTasks(t, media, 4, recs); slices.Contains(got, "slow") {
		t.Errorf("tasks ran on %v, want all on fast", got)
	}
}

// Cost makes an equally fast worker the last choice.
func TestCostSteersWork(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	recs := map[string]*recorder{}
	for _, name := range []string{"pricey", "cheap"} {
		recs[name] = &recorder{release: make(chan struct{})}
		close(recs[name].release)
		c.startWorker(name, recs[name].exec, 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"libx264"}}))
	}
	c.m.mu.Lock()
	c.m.workers["pricey"].Cost = 3
	c.m.mu.Unlock()
	if got := c.runTasks(t, media, 4, recs); slices.Contains(got, "pricey") {
		t.Errorf("tasks ran on %v, want all on cheap", got)
	}
}

// A slower worker still takes a task when the faster one is busy for
// longer than the slow one would take.
func TestSlowWorkerTakesTaskWhenFastIsBusy(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	fast := &recorder{release: make(chan struct{})}
	slow := &recorder{release: make(chan struct{})}
	close(slow.release)
	// fast can run only one task at a time.
	c.startWorker("fast", fast.exec, 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"libx264"}, Budget: api.Resources{Threads: 8, MemoryGB: 16}}))
	c.startWorker("slow", slow.exec, 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"libx264"}}))
	c.learnSpeeds(map[string]map[string]float64{"slow": {"x264": 1, "decode": 1}, "fast": {"x264": 2, "decode": 2}})
	r := &Runner{M: c.m, Tag: "m", Prober: fakeProber{}}
	// A long task occupies fast: an 8K-height x264 encode.
	var wg sync.WaitGroup
	long := encodeCommand(t, media, "long", "libx264", "-vf", "scale=-2:4320")
	wg.Go(func() { r.Run(context.Background(), long) })
	waitFor(t, "the long task to start on fast", func() bool { return fast.count() == 1 })
	short := encodeCommand(t, media, "short", "libx264", "-vf", "scale=-2:480")
	done := make(chan error, 1)
	go func() { done <- r.Run(context.Background(), short) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the short task waited for the busy fast worker")
	}
	if slow.count() != 1 {
		t.Errorf("slow ran %d tasks, want 1", slow.count())
	}
	close(fast.release)
	wg.Wait()
}

// With a fast worker busy, two queued tasks that would each be held
// for it don't both wait: it can take only one when it's free, so the
// slow worker takes the other.
func TestOneTaskHeldPerBusyWorker(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	fast := &recorder{release: make(chan struct{})}
	slow := &recorder{release: make(chan struct{})}
	close(slow.release)
	// fast can run only one task at a time.
	c.startWorker("fast", fast.exec, 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"libx264"}, Budget: api.Resources{Threads: 8, MemoryGB: 16}}))
	c.startWorker("slow", slow.exec, 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"libx264"}}))
	c.learnSpeeds(map[string]map[string]float64{"slow": {"x264": 1, "decode": 1}, "fast": {"x264": 4, "decode": 4}})
	r := &Runner{M: c.m, Tag: "m", Prober: fakeProber{}}
	var wg sync.WaitGroup
	first := encodeCommand(t, media, "first", "libx264", "-vf", "scale=-2:1080")
	wg.Go(func() { r.Run(context.Background(), first) })
	waitFor(t, "the first task to start on fast", func() bool { return fast.count() == 1 })
	// Each is as big as fast's: 1.25 x (1/4 + 1/4) of it is still less
	// than the whole of it that slow would take, so each alone would be
	// held for fast.
	for _, name := range []string{"second", "third"} {
		argv := encodeCommand(t, media, name, "libx264", "-vf", "scale=-2:1080")
		wg.Go(func() { r.Run(context.Background(), argv) })
	}
	waitFor(t, "slow to take one", func() bool { return slow.count() == 1 })
	time.Sleep(5 * c.m.poll)
	if n := slow.count(); n != 1 {
		t.Errorf("slow ran %d tasks, want 1: the other waits for fast", n)
	}
	close(fast.release)
	wg.Wait()
	if n := fast.count(); n != 2 {
		t.Errorf("fast ran %d tasks, want 2", n)
	}
}

// A worker's report of its task's peak memory raises the estimate for
// that encoder and height.
func TestMemoryLearnedFromPeakRSS(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	c.startWorker("render1", func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		ffmpeg.ReportUsage(ctx, ffmpeg.Usage{CPU: time.Second, PeakRSS: 20e9})
		return writeOutputs(argv)
	}, 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"libsvtav1"}}))
	r := &Runner{M: c.m, Tag: "m"}
	argv := encodeCommand(t, media, "big", "libsvtav1", "-vf", "scale=-2:2160")
	before := memoryFor("libsvtav1", 2160)
	if err := r.Run(context.Background(), argv); err != nil {
		t.Fatal(err)
	}
	c.m.mu.Lock()
	after := c.m.memoryLocked("libsvtav1", 2160)
	c.m.mu.Unlock()
	// Estimated 1 GB decoding plus 6.3 for the encode; it used 20, so
	// the encode takes the other 12.7.
	if want := before + 20 - (1 + before); !near(after, want) {
		t.Errorf("memory estimate = %g GB, want %g", after, want)
	}
	spec, _, _ := r.task(context.Background(), argv[1:], 0)
	if got := spec.Needs.Resources.MemoryGB; !near(got, 20) {
		t.Errorf("the next task's estimate = %g GB, want 20", got)
	}
}
