package master

import (
	"strings"
	"testing"
)

// TestHardwareScale checks that a hardware scaler's height is read as
// the software one's is.
func TestHardwareScale(t *testing.T) {
	for _, tt := range []struct {
		filter string
		want   int
	}{
		{"scale=3840:2160:flags=lanczos", 2160},
		{"vpp_qsv=w=3840:h=2160:format=p010", 2160},
		{"scale_cuda=1920:1080:format=p010le", 1080},
		{"scale_vaapi=w=1280:h=720", 720},
		{"format=yuv420p", 0},
	} {
		if got := outputOf([]string{"-vf", tt.filter, "-c:v", "hevc_qsv"}).height; got != tt.want {
			t.Errorf("height of %q = %d, want %d", tt.filter, got, tt.want)
		}
	}
}

// TestWorkOfHWDecode checks that decoding on a GPU is reckoned apart
// from decoding on the CPU, whose speed it says nothing about.
func TestWorkOfHWDecode(t *testing.T) {
	args := []string{"-y", "-hwaccel", "qsv", "-i", "in.mov", "-c:v", "hevc_qsv", "a.partial"}
	w := workOf(args, func(a string) bool { return strings.HasSuffix(a, ".partial") }, source{width: 3840, height: 2160, frames: 1800})
	if w["decode"] != 0 || w["hw-decode"] <= 0 {
		t.Errorf("workOf() = %v, want hw-decode and no decode", w)
	}
}
