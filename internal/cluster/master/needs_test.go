package master

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

func TestNeedsOf(t *testing.T) {
	isOut := func(a string) bool { return strings.Contains(a, ".partial-") }
	in := []string{"-y", "-i", "/m/src.mov"}
	for _, tt := range []struct {
		name     string
		args     []string
		encoders []string
		threads  float64
		memory   float64
		sessions map[string]int
	}{
		{
			name: "a software ladder",
			args: append(slices.Clone(in),
				"-vf", "scale=854:480:flags=lanczos", "-c:v", "libx264", "a.partial-x.mp4",
				"-vf", "scale=3840:2160", "-c:v", "libsvtav1", "b.partial-x.mp4",
				"-vf", "scale=7680:-2", "-c:v", "libx265", "c.partial-x.mp4"),
			encoders: []string{"libsvtav1", "libx264", "libx265"},
			threads:  2 + 4 + 16 + 32,
			memory:   1 + (0.3 + 1.5*0.0494) + (0.3 + 6) + (0.3 + 3*4),
		},
		{
			name: "hardware encodes take sessions",
			args: append(slices.Clone(in),
				"-vf", "scale=1920:1080", "-c:v", "hevc_qsv", "-qsv_device", "{device}", "a.partial-x.mp4",
				"-vf", "scale=3840:2160", "-c:v", "hevc_qsv", "b.partial-x.mp4",
				"-c:v", "h264_nvenc", "c.partial-x.mp4"),
			encoders: []string{"h264_nvenc", "hevc_qsv"},
			threads:  5,
			memory:   2.5,
			sessions: map[string]int{"qsv": 2, "nvenc": 1},
		},
		{
			name:     "audio, copied video and a poster",
			args:     append(slices.Clone(in), "-vn", "-c:a", "aac", "a.partial-x.mp4", "-c", "copy", "b.partial-x.mp4", "-frames:v", "1", "-c:v", "libaom-av1", "p.partial-x.avif"),
			encoders: []string{"aac", "libaom-av1"},
			threads:  5,
			memory:   1.7,
		},
	} {
		n := needsOf(tt.args, isOut, source{}, nil)
		if !slices.Equal(n.Encoders, tt.encoders) {
			t.Errorf("%s: encoders = %v, want %v", tt.name, n.Encoders, tt.encoders)
		}
		r := n.Resources
		if r.Threads != tt.threads || abs(r.MemoryGB-tt.memory) > 0.06 {
			t.Errorf("%s: threads %g, memory %g; want %g, %g", tt.name, r.Threads, r.MemoryGB, tt.threads, tt.memory)
		}
		if len(r.Sessions) != len(tt.sessions) {
			t.Errorf("%s: sessions = %v, want %v", tt.name, r.Sessions, tt.sessions)
		}
		for k, v := range tt.sessions {
			if r.Sessions[k] != v {
				t.Errorf("%s: sessions = %v, want %v", tt.name, r.Sessions, tt.sessions)
			}
		}
	}
}

func TestDecodeThreads(t *testing.T) {
	isOut := func(a string) bool { return a == "out" }
	fourK, eightK := source{width: 3840, height: 2160}, source{width: 7680, height: 4320}
	sw := []string{"-i", "/m/src.mov"}
	hw := []string{"-hwaccel", "qsv", "-i", "/m/src.mov"}
	hd, uhd := "scale=1920:1080", "scale=3840:2160"
	for _, tt := range []struct {
		name  string
		input []string
		src   source
		opts  []string
		want  float64
	}{
		{"fast encoder, bigger source", sw, fourK, []string{"-vf", hd, "-c:v", "libx264", "out"}, 10},
		{"8K source reaches the limit", sw, eightK, []string{"-vf", hd, "-c:v", "libx264", "out"}, 16},
		{"same size", sw, source{width: 1920, height: 1080}, []string{"-vf", hd, "-c:v", "libx264", "out"}, 3},
		{"slow encoder", sw, fourK, []string{"-vf", uhd, "-c:v", "libx265", "out"}, 3},
		{"slower outputs hold a fast one back", sw, fourK, []string{"-vf", hd, "-c:v", "libx264", "out", "-vf", uhd, "-c:v", "libaom-av1", "out"}, 2},
		{"height unset is the source's", sw, fourK, []string{"-c:v", "libx264", "out"}, 5},
		{"hardware encoder", sw, fourK, []string{"-vf", uhd, "-c:v", "hevc_nvenc", "out"}, 5},
		{"hardware decoder", hw, fourK, []string{"-vf", hd, "-c:v", "libx264", "out"}, 2},
		{"unknown source", sw, source{}, []string{"-vf", hd, "-c:v", "libx264", "out"}, 2},
		{"audio only", sw, fourK, []string{"-vn", "-c:a", "aac", "out"}, 2},
		{"a poster", sw, fourK, []string{"-frames:v", "1", "-c:v", "mjpeg", "out"}, 2},
	} {
		if got := decodeThreads(slices.Concat(tt.input, tt.opts), isOut, tt.src); got != tt.want {
			t.Errorf("%s: got %g threads, want %g", tt.name, got, tt.want)
		}
	}
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

// A task's estimate counts decoding its probed source, so workers don't
// run more 4K to 1080p encodes at once than they have CPU for.
func TestTaskCountsDecoding(t *testing.T) {
	c := newTestCluster(t)
	r := &Runner{M: c.m, Tag: "m", Prober: fakeProber{}}
	argv := encodeCommand(t, c.media(), "a", "libx264", "-vf", "scale=1920:1080")
	spec, _, err := r.task(context.Background(), argv[1:], 0)
	if err != nil {
		t.Fatal(err)
	}
	need := spec.Needs.Resources
	if need.Threads != 18 {
		t.Errorf("task needs %g threads, want 18", need.Threads)
	}
	for _, tt := range []struct {
		threads float64
		want    int
	}{{24, 2}, {32, 2}, {64, 5}} {
		budget := api.Resources{Threads: tt.threads, MemoryGB: 100}
		free, got := budget, 0
		for fitsFree(need, free, budget) {
			free.Threads -= need.Threads
			free.MemoryGB -= need.MemoryGB
			got++
		}
		if got != tt.want {
			t.Errorf("a %g-thread worker runs %d at once, want %d", tt.threads, got, tt.want)
		}
	}
}
