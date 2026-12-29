package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
)

// Work is how long something takes a typical 16-thread worker, in
// seconds, by encoder family and "decode": see api.Task.Work.
type Work = map[string]float64

// family is an encoder's speed class: its family for software
// encoders, "hw-<kind>" for hardware ones.
func family(encoder string) string {
	if k := api.DeviceKind(encoder); k != "" {
		return "hw-" + k
	}
	for _, f := range []string{"svtav1", "aom", "rav1e", "x265", "x264"} {
		if strings.Contains(encoder, f) {
			return f
		}
	}
	return "other"
}

// refSpeeds are rough speeds on a typical 16-thread worker, in
// megapixel-frames per second: enough to tell a task of minutes from
// one of hours until each worker's own speeds are learned.
var refSpeeds = map[string]float64{
	"svtav1": 80, "aom": 20, "rav1e": 20, "x265": 60, "x264": 300, "other": 100,
	"decode": 2000, "hw-decode": 2000,
}

// hardwareSpeed is refSpeeds for any hardware encoder.
const hardwareSpeed = 800

func refSpeed(fam string) float64 {
	if s, ok := refSpeeds[fam]; ok {
		return s
	}
	if strings.HasPrefix(fam, "hw-") {
		return hardwareSpeed
	}
	return refSpeeds[fam]
}

// source is what a task's work is reckoned from: its input's frame
// size and length in frames.
type source struct {
	width, height int
	frames        float64
}

func (s source) mpx(height int) float64 {
	if height <= 0 {
		height = s.height
	}
	return float64(height) * float64(height) * 16 / 9 / 1e6 * s.frames
}

// outputWork adds what an output with options o adds to w.
func outputWork(w Work, o outputOpts, src source) {
	switch {
	case o.video == "":
		// Audio: too little to matter.
	case o.still:
		w["other"] += 1
	default:
		f := family(o.video)
		w[f] += src.mpx(o.height) / refSpeed(f)
	}
}

// workOf estimates an ffmpeg command's work, as needsOf estimates its
// resources, for a source src.
func workOf(args []string, isOutput func(string) bool, src source) Work {
	decode := "decode"
	if i := slices.Index(args, "-i"); i > 0 && slices.Contains(args[:i], "-hwaccel") {
		// Apart from "decode", so that it doesn't teach the master that
		// the worker's CPU decodes faster than it does.
		decode = "hw-decode"
	}
	w := Work{decode: float64(src.width) * float64(src.height) * src.frames / 1e6 / refSpeed(decode)}
	start := 0
	for i, a := range args {
		if !isOutput(a) {
			continue
		}
		outputWork(w, outputOf(args[start:i]), src)
		start = i + 1
	}
	return w
}

func total(w Work) float64 {
	t := 0.0
	for _, v := range w {
		t += v
	}
	return t
}

// learned is what the master has learned from finished tasks, kept in
// a file so it survives a restart.
type learned struct {
	// Speeds are each worker's speed factor by family: how many times
	// faster than refSpeeds it is.
	Speeds map[string]map[string]float64 `json:"speeds"`
	// Memory is the most memory seen per encoder and output height, in
	// GB, keyed "encoder@height".
	Memory map[string]float64 `json:"memory"`
}

// LearnedFile is where the master keeps what it learns, in its goal
// directory.
const LearnedFile = "learned.json"

// LoadLearned reads what the master learned before from path, and
// saves to it from now on.
func (m *Master) LoadLearned(path string) error {
	l := learned{Speeds: map[string]map[string]float64{}, Memory: map[string]float64{}}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(data, &l); err != nil {
			return fmt.Errorf("reading %s: %w", path, err)
		}
		if l.Speeds == nil {
			l.Speeds = map[string]map[string]float64{}
		}
		if l.Memory == nil {
			l.Memory = map[string]float64{}
		}
	}
	m.mu.Lock()
	m.learned, m.learnedPath = l, path
	m.mu.Unlock()
	return nil
}

// saveLearnedLocked writes what's been learned, if there's a file for
// it. Failures are logged: learning is an optimization.
func (m *Master) saveLearnedLocked() {
	if m.learnedPath == "" {
		return
	}
	data, err := json.MarshalIndent(m.learned, "", "  ")
	if err == nil {
		err = pki.WriteFile(m.learnedPath, append(data, '\n'), 0o644)
	}
	if err != nil {
		slog.Warn("Couldn't save learned speeds", "path", m.learnedPath, "err", err)
	}
}

// factorLocked is worker w's speed factor for fam: learned, or until
// then estimated from its thread budget for software (a 32-thread
// worker is about twice a typical 16-thread one), and 1 for hardware.
func (m *Master) factorLocked(w *workerState, fam string) float64 {
	if f, ok := m.learned.Speeds[w.Name][fam]; ok {
		return f
	}
	return seedFactor(w.Caps, fam)
}

// seedFactor is a worker's speed factor for fam before any is learned.
func seedFactor(c api.Caps, fam string) float64 {
	if strings.HasPrefix(fam, "hw-") {
		return 1
	}
	threads := c.Budget.Threads
	if threads <= 0 {
		return 1
	}
	return min(4, max(0.25, threads/16))
}

// secondsLocked estimates how long work takes worker w.
func (m *Master) secondsLocked(w *workerState, work Work) float64 {
	s := 0.0
	for f, v := range work {
		s += v / m.factorLocked(w, f)
	}
	return s
}

// learnSpeedLocked updates worker w's speeds from a task of work that
// took elapsed. Each family in it moves toward the observed speed in
// proportion to its share of the work: all the way the first time,
// halfway after that, so one odd task doesn't swing it far.
//
// Elapsed is wall time, so a task that shared the worker with others
// looks slower than it would alone; the speeds reflect a worker as it's
// actually used.
func (m *Master) learnSpeedLocked(w *workerState, work Work, elapsed time.Duration) {
	predicted, all := m.secondsLocked(w, work), total(work)
	if predicted <= 0 || all <= 0 || elapsed < time.Second {
		return
	}
	r := min(10, max(0.1, predicted/elapsed.Seconds()))
	speeds := m.learned.Speeds[w.Name]
	if speeds == nil {
		speeds = map[string]float64{}
		if m.learned.Speeds == nil {
			m.learned.Speeds = map[string]map[string]float64{}
		}
		m.learned.Speeds[w.Name] = speeds
	}
	for f, v := range work {
		if v <= 0 {
			continue
		}
		weight := v / all
		if _, ok := speeds[f]; ok {
			weight /= 2
		}
		speeds[f] = round3(m.factorLocked(w, f) * math.Pow(r, weight))
	}
	m.saveLearnedLocked()
}

func round3(f float64) float64 { return math.Round(f*1000) / 1000 }

func memKey(encoder string, height int) string { return fmt.Sprintf("%s@%d", encoder, height) }

// memoryLocked is memoryFor, raised to the most seen for encoder at
// height.
func (m *Master) memoryLocked(encoder string, height int) float64 {
	return max(memoryFor(encoder, height), m.learned.Memory[memKey(encoder, height)])
}

// learnMemoryLocked raises the memory estimates for a task's software
// outputs when its process used more than estimated, sharing the
// excess among them in proportion to their estimates, so the same task
// would now be estimated at what it used.
func (m *Master) learnMemoryLocked(t *task, peakRSS int64) {
	est := t.spec.Needs.Resources.MemoryGB
	used := float64(peakRSS) / 1e9
	if est <= 0 || used <= est {
		return
	}
	type out struct {
		encoder string
		height  int
		gb      float64
	}
	var outs []out
	sum := 0.0
	marker := ".partial-" + api.Attempt
	start := 0
	for i, a := range t.spec.Args {
		if !strings.Contains(a, marker) {
			continue
		}
		o := outputOf(t.spec.Args[start:i])
		start = i + 1
		if o.video == "" || o.still || api.DeviceKind(o.video) != "" {
			continue
		}
		gb := m.memoryLocked(o.video, o.height)
		outs = append(outs, out{o.video, o.height, gb})
		sum += gb
	}
	if sum <= 0 {
		return
	}
	if m.learned.Memory == nil {
		m.learned.Memory = map[string]float64{}
	}
	for _, o := range outs {
		m.learned.Memory[memKey(o.encoder, o.height)] = math.Round((o.gb+(used-est)*o.gb/sum)*100) / 100
	}
	{
		slog.Info("A task used more memory than estimated; raising the estimates", "task", t.label, "estimated_gb", est, "used_gb", math.Round(used*10)/10)
		m.saveLearnedLocked()
	}
}
