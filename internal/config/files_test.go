package config

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFilesOutput(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
output: files
streamdir: Hyperdeck
renditions:
  hd: {encoder: h264, height: 1080, file: "{name}.HD.mov"}
  small: {encoder: h264, height: 480}
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if r.Output != OutputFiles || r.Streamdir != filepath.Join(dir, "Hyperdeck") {
		t.Errorf("output %q in %q", r.Output, r.Streamdir)
	}
	for name, want := range map[string]string{"hd": "v.HD.mov", "small": "v.{rendition}.mp4", "h264-720": "v.{rendition}.mp4"} {
		if got := r.Renditions[name].File; got != want {
			t.Errorf("%s file = %q, want %q", name, got, want)
		}
	}
	if r.Encoders["h264"].AudioArgs != nil {
		t.Errorf("h264 audio_args = %q, want unset", r.Encoders["h264"].AudioArgs)
	}
}

func TestFilesOutputErrors(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"output", "output: dvd", `output must be "stream" or "files"`},
		{"stream file", "renditions: {h264-480: {file: a.mov}}", "file is only for output: files"},
		{"field", "output: files\nrenditions: {h264-480: {file: '{name}.{fps}.mov'}}", "unknown field {fps}"},
		{"absolute", "output: files\nrenditions: {h264-480: {file: /tmp/a.mov}}", "relative path under streamdir"},
		{"escape", "output: files\nrenditions: {h264-480: {file: ../a.mov}}", "relative path under streamdir"},
		{"extension", "output: files\nrenditions: {h264-480: {file: '{name}'}}", "needs an extension"},
		{"keep", "output: files\nrenditions: {h264-480: {keep: all}}", "keep: all is only for streams"},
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

// A files output may be nothing but its sources, with copy_sources.
func TestFilesOutputSourcesOnly(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
output: files
copy_sources: true
encoders: {h264: null, h265: null, av1: null}
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if len(r.Renditions) != 0 {
		t.Errorf("renditions = %v, want none", slices.Collect(maps.Keys(r.Renditions)))
	}
}
