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
