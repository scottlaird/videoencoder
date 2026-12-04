package master

import (
	"slices"
	"strings"
	"testing"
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
		n := needsOf(tt.args, isOut, nil)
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

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}
