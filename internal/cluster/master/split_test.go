package master

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

// ladder is output options for encoder at each height.
func ladder(encoder string, heights ...int) [][]string {
	var out [][]string
	for _, h := range heights {
		out = append(out, []string{"-vf", fmt.Sprintf("scale=-2:%d", h), "-c:v", encoder})
	}
	return out
}

func workers(n int, c api.Caps) []splitWorker {
	return slices.Repeat([]splitWorker{{caps: c}}, n)
}

var cpu = api.Caps{Encoders: []string{"libsvtav1", "libx264", "libx265"}, Budget: api.Resources{Threads: 32, MemoryGB: 64}}

func TestSplitStage(t *testing.T) {
	tenMinutes := 10 * 60 * 30.0 // frames at 30 fps
	qsvHost := api.Caps{
		Encoders: []string{"libx264", "hevc_qsv"},
		Devices:  []api.Device{{Kind: "qsv", Sessions: 2}},
		Budget:   api.Resources{Threads: 16, MemoryGB: 32},
	}
	tests := []struct {
		name  string
		stage Stage
		ws    []splitWorker
		want  [][]int
	}{
		{
			name:  "a short 1080p ladder stays whole",
			stage: Stage{Width: 1920, Height: 1080, Frames: 60 * 30, Outputs: ladder("libx264", 360, 480, 720, 1080)},
			ws:    workers(3, cpu),
			want:  [][]int{{0, 1, 2, 3}},
		},
		{
			name:  "a 30-second 8K AV1 ladder, a few minutes of work, splits",
			stage: Stage{Width: 7680, Height: 4320, Frames: 30 * 30, Outputs: ladder("libsvtav1", 480, 720, 1080, 1440, 2160, 4320)},
			ws:    workers(3, cpu),
			want:  [][]int{{0, 1, 2, 3}, {4}, {5}},
		},
		{
			name:  "one worker keeps it whole",
			stage: Stage{Width: 7680, Height: 4320, Frames: tenMinutes, Outputs: ladder("libsvtav1", 480, 720, 1080, 1440, 2160, 4320)},
			ws:    workers(1, cpu),
			want:  [][]int{{0, 1, 2, 3, 4, 5}},
		},
		{
			name:  "an 8K AV1 ladder splits across three workers by size",
			stage: Stage{Width: 7680, Height: 4320, Frames: tenMinutes, Outputs: ladder("libsvtav1", 480, 720, 1080, 1440, 2160, 4320)},
			ws:    workers(3, cpu),
			want:  [][]int{{0, 1, 2, 3}, {4}, {5}},
		},
		{
			name: "hardware renditions stay together, on a worker that has the device",
			stage: Stage{Width: 3840, Height: 2160, Frames: tenMinutes,
				Outputs: append(ladder("hevc_qsv", 720, 1080), ladder("libx265", 1080, 2160)...)},
			ws:   []splitWorker{{caps: qsvHost}, {caps: cpu}, {caps: cpu}},
			want: [][]int{{0, 1}, {2}, {3}},
		},
		{
			name:  "a batch no worker has the memory for is split",
			stage: Stage{Width: 3840, Height: 2160, Frames: 30, Outputs: ladder("libsvtav1", 2160, 2160)},
			ws:    workers(1, api.Caps{Encoders: []string{"libsvtav1"}, Budget: api.Resources{Threads: 16, MemoryGB: 8}}),
			want:  [][]int{{0}, {1}},
		},
		{
			name:  "no workers known keeps it whole",
			stage: Stage{Width: 7680, Height: 4320, Frames: tenMinutes, Outputs: ladder("libsvtav1", 1080, 2160, 4320)},
			want:  [][]int{{0, 1, 2}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitStage(tt.stage, tt.ws, nil)
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("splitStage() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Split waits out the restart grace, so workers coming back count, and
// then splits for the workers connected.
func TestSplitWaitsForWorkers(t *testing.T) {
	start := time.Now()
	c := newTestCluster(t, func(m *Master) { m.AdoptGrace = 500 * time.Millisecond })
	for _, name := range []string{"render1", "render2"} {
		var ran atomic.Int32
		c.startWorker(name, fakeFFmpeg(&ran), 20*time.Millisecond, withCaps(cpu))
	}
	s := Stage{Width: 7680, Height: 4320, Frames: 10 * 60 * 30, Outputs: ladder("libsvtav1", 1080, 4320)}
	got := c.m.Split(context.Background(), s)
	if time.Since(start) < 500*time.Millisecond { // at least the grace
		t.Error("Split() returned before the grace period ended")
	}
	if fmt.Sprint(got) != "[[0] [1]]" {
		t.Errorf("Split() = %v, want one batch per worker", got)
	}
}

// With workers of different sizes, a ladder is split so each batch can
// go to a different worker: the biggest batch to the worker with the
// most memory, and so on down, rather than every batch sized for the
// biggest and the small workers left out. These are rainier3's numbers:
// the cluster's budgets and what the master had learned of memory.
func TestSplitFitsEachWorker(t *testing.T) {
	learned := map[string]float64{
		"libsvtav1@480": 1.55, "libsvtav1@720": 1.72, "libsvtav1@1080": 3.99, "libsvtav1@1440": 8.5,
		"libsvtav1@2160": 19.68, "libsvtav1@3240": 39.58, "libsvtav1@4320": 42.56,
		"libx265@480": 1.4, "libx265@720": 1.83, "libx265@1080": 2.53, "libx265@1440": 3.61, "libx265@2160": 7.58,
	}
	mem := func(e string, h int) float64 { return max(memoryFor(e, h), learned[memKey(e, h)]) }
	budgets := []float64{432.48, 52.4, 24.56, 24.48}
	var ws []splitWorker
	for _, b := range budgets {
		ws = append(ws, splitWorker{caps: api.Caps{Encoders: []string{"libsvtav1", "libx265"}, Budget: api.Resources{Threads: 32, MemoryGB: b}}})
	}
	s := Stage{Width: 7680, Height: 4320, Frames: 10 * 60 * 30,
		Outputs: append(ladder("libsvtav1", 480, 720, 1080, 1440, 2160, 3240, 4320), ladder("libx265", 480, 720, 1080, 1440, 2160)...)}
	got := splitStage(s, ws, mem)
	if len(got) != len(budgets) {
		t.Fatalf("splitStage() = %v, want %d batches", got, len(budgets))
	}
	var need []float64
	for _, b := range got {
		gb := 1.0 // decoding
		for _, i := range b {
			o := outputOf(s.Outputs[i])
			gb += mem(o.video, o.height)
		}
		need = append(need, gb)
	}
	slices.SortFunc(need, func(a, b float64) int { return int(b*100) - int(a*100) })
	for i, gb := range need {
		if gb > budgets[i] {
			t.Errorf("batches need %.1f GB, largest first; number %d doesn't fit worker number %d by memory (%.1f GB): %v", need, i+1, i+1, budgets[i], got)
		}
	}
}
