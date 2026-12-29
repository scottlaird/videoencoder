package plan

import (
	"slices"
	"strings"
	"testing"

	"github.com/scottlaird/videoencoder/internal/config"
)

// TestJobHWDecode checks that an encoder with hwdecode uses it for the
// sources it suits, and for the rest makes exactly the job it would
// without it.
func TestJobHWDecode(t *testing.T) {
	target := func(hw *config.HWDecode) *Target {
		return &Target{Name: "h265-2160", Width: 3840, Height: 2160, Quality: 22,
			Encoder: config.Encoder{Codec: "hevc_qsv", QualityFlag: "-global_quality",
				Args:      []string{"-qsv_device", "{device}", "-preset", "medium", "-pix_fmt", "p010le", "-tag:v", "hvc1"},
				ExtraArgs: []string{"-pix_fmt", "p010le", "-g", "60"},
				HWDecode:  hw}}
	}
	qsv := &config.HWDecode{
		InputArgs: []string{"-hwaccel", "qsv", "-hwaccel_output_format", "qsv"},
		Filter:    "vpp_qsv=w={width}:h={height}:format=p010",
	}
	only := *qsv
	only.Codecs = []string{"prores"}
	tests := []struct {
		name    string
		hw      *config.HWDecode
		codec   string
		toneMap bool
		want    bool
	}{
		{"hevc", qsv, "hevc", false, true},
		{"prores isn't a default codec", qsv, "prores", false, false},
		{"unknown codec", qsv, "", false, false},
		{"tone-mapped", qsv, "hevc", true, false},
		{"listed codec", &only, "prores", false, true},
		{"unlisted codec", &only, "hevc", false, false},
	}
	for _, tt := range tests {
		src := Source{Label: "main", Path: "/in.mov", ID: "id1", Codec: tt.codec}
		got, soft := target(tt.hw).Job(src, "out", tt.toneMap), target(nil).Job(src, "out", tt.toneMap)
		if !tt.want {
			if got.Cmdline() != soft.Cmdline() || got.Key != soft.Key || got.InputArgs != nil {
				t.Errorf("%s: got\n %s\nwant the software job\n %s", tt.name, got.Cmdline(), soft.Cmdline())
			}
			continue
		}
		wantBase := "ffmpeg -loglevel warning -stats -y -abort_on empty_output_stream -hwaccel qsv -hwaccel_output_format qsv -i /in.mov"
		if base := strings.Join(got.Base, " "); base != wantBase {
			t.Errorf("%s: base =\n %s\nwant\n %s", tt.name, base, wantBase)
		}
		wantArgs := "-vf vpp_qsv=w=3840:h=2160:format=p010 -c:v hevc_qsv -qsv_device {device} -preset medium -tag:v hvc1 -g 60 -global_quality 22 -an"
		if args := strings.Join(got.Args, " "); args != wantArgs {
			t.Errorf("%s: args =\n %s\nwant\n %s", tt.name, args, wantArgs)
		}
		if got.Key == soft.Key {
			t.Errorf("%s: key %s is the software job's", tt.name, got.Key)
		}
		if n := len(got.InputArgs); !slices.Equal(got.InputArgs, got.Base[len(got.Base)-2-n:len(got.Base)-2]) {
			t.Errorf("%s: InputArgs = %q, want the options before -i in %q", tt.name, got.InputArgs, got.Base)
		}
	}
}
