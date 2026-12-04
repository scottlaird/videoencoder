package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const profilesProject = `
profiles:
  fast:
    encoders:
      h264: {preset: x264-faster, extra_args: [-tune, fastdecode]}
      h265: {codec: hevc_qsv, quality_flag: -global_quality, quality: 25}
    tune: {target_vmaf: 93}
  full:
    encoders:
      av1: {preset: svtav1-p5, args: [-preset, "2", -pix_fmt, yuv420p10le]}
    renditions:
      h264-480: null
pipelines:
  web:
    stages:
      - {name: fast, profile: fast, renditions: ["*-480", "*-1080"], tune: true}
      - {name: full, profile: full, tune: true, after: fast}
`

// A profile swaps encoders wholesale, drops the qualities set for the
// encoders it replaced, and keeps its own tuned ones.
func TestWithProfile(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, ProjectFile), profilesProject+`
encoders:
  h265: {extra_args: [-x265-params, aq-mode=3]}
`)
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
renditions:
  h265-1080: {quality: 21, tuned_for: libx265}
  h264-1080: {quality: 19, tuned_for: libx264}
profiles:
  fast:
    renditions:
      h265-1080: {quality: 23, tuned_for: hevc_qsv}
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	fast, err := r.WithProfile("fast")
	if err != nil {
		t.Fatalf("WithProfile(fast) = %v", err)
	}
	if fast.Profile != "fast" {
		t.Errorf("Profile = %q", fast.Profile)
	}
	h265 := fast.Encoders["h265"]
	if h265.Codec != "hevc_qsv" || h265.ExtraArgs != nil {
		t.Errorf("fast h265 = %+v, want hevc_qsv without the video's x265 extra_args", h265)
	}
	if got := fast.Encoders["h264"].ExtraArgs; !slices.Equal(got, []string{"-tune", "fastdecode"}) {
		t.Errorf("fast h264 extra_args = %q", got)
	}
	for name, want := range map[string]float64{
		"h265-1080": 23, // the profile's tuned value
		"h265-720":  25, // the profile encoder's
		"h264-1080": 18, // replaced encoder: x264-faster's, not 19
	} {
		if got := fast.Renditions[name].Quality; got != want {
			t.Errorf("fast %s quality = %g, want %g", name, got, want)
		}
	}
	if fast.Tune.TargetVMAF != 93 || len(fast.Tune.Ranges) == 0 {
		t.Errorf("fast tune = %+v, want target 93 with the default ranges", fast.Tune)
	}
	// The video's own config is untouched.
	if got := r.Renditions["h265-1080"].Quality; got != 21 {
		t.Errorf("base h265-1080 quality = %g, want 21", got)
	}
	if r.Encoders["h265"].Codec != "libx265" {
		t.Errorf("base h265 codec = %q", r.Encoders["h265"].Codec)
	}

	full, err := r.WithProfile("full")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := full.Renditions["h264-480"]; ok {
		t.Error("full kept h264-480, which it deletes")
	}
	if got := full.Renditions["h265-1080"].Quality; got != 21 {
		t.Errorf("full h265-1080 = %g, want the video's 21: full doesn't replace h265", got)
	}

	if _, err := r.WithProfile("nope"); err == nil {
		t.Error("WithProfile(nope) succeeded")
	}
}

func TestPipeline(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, ProjectFile), profilesProject)
	write(t, filepath.Join(dir, "v"+SidecarSuffix), "sources: {main: v.mov}\n")
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.Pipeline("web")
	if err != nil {
		t.Fatal(err)
	}
	fast, full := p.Stages[0], p.Stages[1]
	if !fast.Matches("av1-1080") || fast.Matches("av1-720") || !full.Matches("av1-720") {
		t.Error("stage renditions don't match as written")
	}
	if fast.Pref(0) != 1 || full.Pref(1) != 2 || !full.Publishes() {
		t.Error("stage defaults are wrong")
	}
	def, err := r.Pipeline("")
	if err != nil {
		t.Fatal(err)
	}
	if len(def.Stages) != 1 || def.Stages[0].Name != DefaultPipeline || def.Stages[0].Profile != "" {
		t.Errorf("implied default pipeline = %+v", def.Stages[0])
	}
	if _, err := r.Pipeline("nope"); err == nil {
		t.Error("Pipeline(nope) succeeded")
	}
}

func TestPipelineErrors(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"no stages", "pipelines: {p: {stages: []}}", "no stages"},
		{"unnamed", "pipelines: {p: {stages: [{profile: x}]}}", "has no name"},
		{"duplicate", "pipelines: {p: {stages: [{name: a}, {name: a}]}}", "two stages"},
		{"after later", "pipelines: {p: {stages: [{name: a, after: b}, {name: b}]}}", "isn't an earlier stage"},
		{"no profile", "pipelines: {p: {stages: [{name: a, profile: x}]}}", `no profile "x"`},
		{"bad glob", `pipelines: {p: {stages: [{name: a, renditions: ["["]}]}}`, "bad rendition glob"},
		{"keep", "renditions: {h264-480: {keep: some}}", "keep must be"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "v"+SidecarSuffix), "sources: {main: v.mov}\n"+tc.yaml+"\n")
			_, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load() = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestUpdateSidecarProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v"+SidecarSuffix)
	write(t, path, "sources: {main: v.mov}\n")
	if err := UpdateSidecar(path, nil, []RenditionUpdate{
		{Name: "h265-1080", Quality: 23, TunedFor: "hevc_qsv", Profile: "fast"},
		{Name: "h265-1080", Quality: 21, TunedFor: "libx265"},
	}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `sources: {main: v.mov}
profiles:
  fast:
    renditions:
      h265-1080:
        tuned_for: hevc_qsv
        quality: 23
renditions:
  h265-1080:
    tuned_for: libx265
    quality: 21
`
	if string(data) != want {
		t.Errorf("sidecar =\n%s\nwant\n%s", data, want)
	}
}

// tuned_for may name the class of device a quality was tuned on.
func TestTunedForDevice(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
encoders: {h265: {codec: hevc_qsv, quality_flag: -global_quality, quality: 25}}
renditions:
  h265-1080: {quality: 23, tuned_for: hevc_qsv qsv/A310}
  h265-720: {quality: 24, tuned_for: hevc_qsv}
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if rd := r.Renditions["h265-1080"]; rd.TunedCodec() != "hevc_qsv" || rd.TunedDevice() != "qsv/A310" {
		t.Errorf("h265-1080 tuned for %q on %q", rd.TunedCodec(), rd.TunedDevice())
	}
	if rd := r.Renditions["h265-720"]; rd.TunedCodec() != "hevc_qsv" || rd.TunedDevice() != "" {
		t.Errorf("h265-720 tuned for %q on %q", rd.TunedCodec(), rd.TunedDevice())
	}
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
renditions:
  h265-1080: {quality: 23, tuned_for: hevc_qsv qsv/A310}
`)
	if _, err := (&Loader{}).Load(Video{Name: "v", Dir: dir}); err == nil || !strings.Contains(err.Error(), "tuned for hevc_qsv, but encoder") {
		t.Errorf("tuned for hevc_qsv, encoded with libx265: Load() = %v", err)
	}
}
