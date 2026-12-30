package config

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func node(t *testing.T, s string) *yaml.Node {
	t.Helper()
	n, err := parseLayer([]byte(s), "test")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMergeInto(t *testing.T) {
	base := `
outdir: a
thumbnails: {enabled: true}
encoders:
  x: {codec: libx264, quality_flag: -crf, args: [-preset, fast]}
renditions:
  one: {encoder: x, height: 480, quality: 18}
  two: {encoder: x, height: 720, quality: 18}
`
	over := `
outdir: b
thumbnails: null
encoders:
  x: {args: [-preset, slow]}
renditions:
  one: {quality: 20, height: null}
  two: null
  three: {encoder: x, height: 1080, quality: 22}
`
	dst := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	mergeInto(dst, node(t, base), "base", "", nil)
	mergeInto(dst, node(t, over), "over", "", nil)

	var got layer
	if err := dst.Load(&got, yaml.WithKnownFields()); err != nil {
		t.Fatal(err)
	}
	if got.Outdir != "b" {
		t.Errorf("outdir = %q, want b (scalar replaced)", got.Outdir)
	}
	if !got.Thumbnails.Enabled {
		t.Error("thumbnails erased; null outside a named map should change nothing")
	}
	x := got.Encoders["x"]
	if x.Codec != "libx264" || !slices.Equal(x.Args, []string{"-preset", "slow"}) {
		t.Errorf("encoder x = %+v; want codec kept and args replaced", x)
	}
	if r := got.Renditions["one"]; r.Quality != 20 || r.Height != 480 {
		t.Errorf("rendition one = %+v; want quality 20 merged over height 480", r)
	}
	if _, ok := got.Renditions["two"]; ok {
		t.Error("rendition two survived a null")
	}
	if _, ok := got.Renditions["three"]; !ok {
		t.Error("rendition three not added")
	}

	out, err := yaml.Dump(dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"outdir: b # over", "height: 480 # base", "quality: 20 # over"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("merged YAML lacks %q:\n%s", want, out)
		}
	}
}

func TestLoadLayers(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "trip")
	global := filepath.Join(root, "global.yaml")

	write(t, global, `
outdir: /scratch/{name}
renditions:
  av1-4320: null
`)
	write(t, filepath.Join(root, "projects", ProjectFile), `
renditions:
  av1-2160: {quality: 34}
  h264-480: null
`)
	write(t, filepath.Join(proj, ProjectFile), `
streamdir: out/{name}
videos:
  hike:
    sources: {hdr: hike-hdr.mov, sdr: hike-sdr.mov}
    renditions:
      av1-1080: {quality: 29}
`)
	write(t, filepath.Join(proj, "hike"+SidecarSuffix), `
renditions:
  av1-2160: {quality: 30}
`)

	l := &Loader{GlobalPath: global, Overrides: map[string]any{"thumbnails": map[string]any{"enabled": false}}}
	r, err := l.Load(Video{Name: "hike", Dir: proj})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}

	checks := []struct {
		what      string
		got, want any
	}{
		{"outdir from global, {name} expanded", r.Outdir, "/scratch/hike"},
		{"streamdir from project, made absolute", r.Streamdir, filepath.Join(proj, "out", "hike")},
		{"sources relative to the video", r.Sources["sdr"], filepath.Join(proj, "hike-sdr.mov")},
		{"source order", strings.Join(r.SourceLabels(), ","), "hdr,sdr"},
		{"sidecar beats parent project", r.Renditions["av1-2160"].Quality, 30.0},
		{"video entry applies", r.Renditions["av1-1080"].Quality, 29.0},
		{"defaults kept underneath", r.Renditions["av1-1080"].Height, uint64(1080)},
		{"command line on top", r.Thumbnails.Enabled, false},
		{"defaults under a partial override", r.Thumbnails.Columns, uint64(5)},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: got %v, want %v", c.what, c.got, c.want)
		}
	}
	for _, gone := range []string{"av1-4320", "h264-480"} {
		if _, ok := r.Renditions[gone]; ok {
			t.Errorf("rendition %s should have been deleted", gone)
		}
	}

	out, err := yaml.Dump(r.Merged)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "quality: 30 # "+filepath.Join(proj, "hike"+SidecarSuffix)) {
		t.Errorf("provenance missing for the sidecar's value:\n%s", out)
	}
}

// TestLoadBareSection checks that a section left empty in a sidecar,
// "tune:" with its contents commented out, keeps the inherited
// settings, while null still deletes a named entry.
func TestLoadBareSection(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {sdr: v.mov}
tune:
#  ranges: [{start: 0s, duration: 30s}]
renditions:
  av1-4320: null
`)
	l := &Loader{GlobalPath: filepath.Join(dir, "none.yaml")}
	r, err := l.Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if err := r.Validate(); err != nil {
		t.Errorf("Validate() = %v", err)
	}
	if got, want := r.Tune.Ranges, []TuneRange{{"0s", "8s"}}; !slices.Equal(got, want) {
		t.Errorf("tune.ranges = %v, want the default %v", got, want)
	}
	if _, ok := r.Renditions["av1-4320"]; ok {
		t.Error("rendition av1-4320 survived a null")
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{
			name:    "typo in a project file names the file",
			files:   map[string]string{ProjectFile: "renditons: {}\nvideos: {v: {sources: {a: a.mov}}}"},
			wantErr: ProjectFile,
		},
		{
			name:    "typo inside a video entry",
			files:   map[string]string{ProjectFile: "videos: {v: {sources: {a: a.mov}, qualty: 3}}"},
			wantErr: "videos.v",
		},
		{
			name:    "sidecar can't define videos",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nvideos: {w: {}}"},
			wantErr: "can't define videos",
		},
		{
			name:    "bad HDR bitrate",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nrenditions: {av1-480: {hdr: {bitrate: fast}}}"},
			wantErr: "hdr: bad bitrate",
		},
		{
			name:    "HDR 2160p model without a base one",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\ntune: {hdr: {vmaf_model_2160: m.json}}"},
			wantErr: "vmaf_model_2160 needs vmaf_model",
		},
		{
			name:    "old tune.duration",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\ntune: {duration: 4s}"},
			wantErr: "now ranges",
		},
		{
			name:    "no tune ranges",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\ntune: {ranges: []}"},
			wantErr: "tune.ranges: at least one",
		},
		{
			name:    "tune range without a start",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\ntune: {ranges: [{start: 0s, duration: 4s}, {duration: 8s}]}"},
			wantErr: "tune.ranges[1].start",
		},
		{
			name:    "empty tune range",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\ntune: {ranges: [{start: 30s, duration: 0s}]}"},
			wantErr: "tune.ranges[0].duration: must be positive",
		},
		{
			name:    "no sources",
			files:   map[string]string{"v" + SidecarSuffix: "poster: {offset: 2s}"},
			wantErr: "no sources",
		},
		{
			name:    "rendition with unknown encoder",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nrenditions: {x: {encoder: vp9, height: 720}}"},
			wantErr: `unknown encoder "vp9"`,
		},
		{
			name:    "bad poster format",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nposter: {formats: [gif]}"},
			wantErr: `unknown format "gif"`,
		},
		{
			name:    "gain map in a format that can't carry one",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nposter: {gainmap_formats: [webp]}"},
			wantErr: `gainmap_formats can't include "webp"`,
		},
		{
			name:    "bad poster offset",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nposter: {offset: later}"},
			wantErr: "poster.offset",
		},
		{
			name:    "publish to an unknown target",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\npublish: {to: [nas]}"},
			wantErr: `no target named "nas"`,
		},
		{
			name:    "target with both dir and s3",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\npublish: {targets: {x: {dir: /d, s3: {bucket: b}}}}"},
			wantErr: "exactly one of dir, link, s3 and command",
		},
		{
			name:    "quality_from an unknown rendition",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nrenditions: {av1-3240: {quality_from: av1-9999}}"},
			wantErr: `quality_from: no rendition "av1-9999"`,
		},
		{
			name:    "quality_from another encoder",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nrenditions: {av1-3240: {quality_from: h265-2160}}"},
			wantErr: `uses encoder "h265"`,
		},
		{
			name: "quality_from loop",
			files: map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\n" +
				"renditions: {av1-3240: {quality_from: av1-4320}, av1-4320: {quality_from: av1-3240}}"},
			wantErr: "quality_from loops",
		},
		{
			name:    "negative tune.jobs",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\ntune: {jobs: -1}"},
			wantErr: "tune.jobs: must be 0",
		},
		{
			name:    "bad segment_duration",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nsegment_duration: 0s"},
			wantErr: "segment_duration: must be positive",
		},
		{
			name:    "encoder naming an unknown preset",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nencoders: {h265: {preset: x265-glacial}}"},
			wantErr: `encoder "h265": no preset "x265-glacial"`,
		},
		{
			name: "preset naming a preset",
			files: map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\n" +
				"presets: {mine: {preset: x265-faster}}\nencoders: {h265: {preset: mine}}"},
			wantErr: "presets can't name a preset",
		},
		{
			name:    "typo in a preset",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\npresets: {mine: {codec: libx265, argz: []}}"},
			wantErr: "argz",
		},
		{
			name: "unknown codec without a quality_flag",
			files: map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\n" +
				"encoders: {vp9: {codec: libvpx-vp9, quality: 30}}\nrenditions: {vp9-720: {encoder: vp9, height: 720}}"},
			wantErr: `quality_flag is required for codec "libvpx-vp9"`,
		},
		{
			name:    "tone_map false without sdr_only",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nencoders: {h265: {tone_map: false}}"},
			wantErr: "tone_map: false needs sdr_only: true",
		},
		{
			name: "rendition of an unknown codec with no quality",
			files: map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\n" +
				"encoders: {vp9: {codec: libvpx-vp9, quality_flag: -crf}}\nrenditions: {vp9-720: {encoder: vp9, height: 720}}"},
			wantErr: `rendition "vp9-720": no quality, and encoder "vp9" has none`,
		},
		{
			name: "quality tuned for another codec",
			files: map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\n" +
				"encoders: {h265: {preset: hevc-videotoolbox}}\n" +
				"renditions: {h265-1080: {quality: 22.5, tuned_for: libx265}}"},
			wantErr: `tuned for libx265, but encoder "h265" is now hevc_videotoolbox`,
		},
		{
			name:    "bad bitrate",
			files:   map[string]string{"v" + SidecarSuffix: "sources: {a: a.mov}\nrenditions: {av1-720: {bitrate: fast}}"},
			wantErr: "bad bitrate",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tt.files {
				write(t, filepath.Join(dir, name), content)
			}
			_, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Load() error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestDefaults(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "v"+SidecarSuffix), "sources: {main: v.mov}")
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(r.Renditions); got != 15 {
		t.Errorf("%d default renditions, want 15", got)
	}
	names := r.RenditionNames()
	if names[0] != "av1-480" || names[len(names)-1] != "h265-2160" {
		t.Errorf("RenditionNames() = %v; want sorted by encoder then height", names)
	}
	if r.Outdir != filepath.Join(dir, "transcodes", "v") {
		t.Errorf("default outdir = %q", r.Outdir)
	}
	if got, want := r.TuneJobs(), max(1, runtime.NumCPU()/8); got != want {
		t.Errorf("default TuneJobs() = %d, want %d (one per 8 threads)", got, want)
	}
	r.Tune.Jobs = 5
	if got := r.TuneJobs(); got != 5 {
		t.Errorf("TuneJobs() with tune.jobs 5 = %d", got)
	}
	if got, want := r.Segment(), 5*time.Second; got != want {
		t.Errorf("default segment = %v, want %v", got, want)
	}
	for name, e := range r.Encoders {
		if !slices.Contains(e.GOPArgs, "{gop}") {
			t.Errorf("encoder %s gop_args = %q; every default should cap its keyframe interval", name, e.GOPArgs)
		}
	}
}

func TestDiscover(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", ProjectFile), "videos: {one: {sources: {s: one.mov}}, two: {sources: {s: two.mov}}}")
	write(t, filepath.Join(root, "a", "two"+SidecarSuffix), "renditions: {}")
	write(t, filepath.Join(root, "b", "c", "three"+SidecarSuffix), "sources: {s: three.mov}")
	write(t, filepath.Join(root, ".hidden", "four"+SidecarSuffix), "sources: {s: four.mov}")
	write(t, filepath.Join(root, "b", "c", "._three"+SidecarSuffix), "\x00\x05\x16\x07") // AppleDouble
	write(t, filepath.Join(root, "b", ProjectFile), "outdir: x")

	videos, err := Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range videos {
		rel, _ := filepath.Rel(root, filepath.Join(v.Dir, v.Name))
		got = append(got, rel)
	}
	want := []string{"a/one", "a/two", "b/c/three"}
	if !slices.Equal(got, want) {
		t.Errorf("Discover() = %v, want %v", got, want)
	}

	one, err := Discover(filepath.Join(root, "b", "c", "three"+SidecarSuffix))
	if err != nil || len(one) != 1 || one[0].Name != "three" {
		t.Errorf("Discover(sidecar) = %v, %v", one, err)
	}
	if _, err := Discover(filepath.Join(root, "b", ProjectFile)); err == nil {
		t.Error("Discover(project file) = nil error, want one")
	}
}

func TestAdHoc(t *testing.T) {
	v, overrides, err := AdHoc([]string{"/v/trip-hdr.mov", "/v/trip-sdr.mov"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Name != "trip-hdr" || v.Dir != "/v" {
		t.Errorf("AdHoc video = %+v", v)
	}
	sources := overrides["sources"].(map[string]any)
	if sources["0"] != "/v/trip-hdr.mov" || sources["1"] != "/v/trip-sdr.mov" {
		t.Errorf("AdHoc sources = %v", sources)
	}
}

func TestParseBitrate(t *testing.T) {
	tests := []struct {
		in      string
		want    uint64
		wantErr bool
	}{
		{"", 0, false},
		{"1500000", 1500000, false},
		{"800k", 800000, false},
		{"2.5M", 2500000, false},
		{"fast", 0, true},
		{"-1M", 0, true},
	}
	for _, tt := range tests {
		got, err := ParseBitrate(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("ParseBitrate(%q) = %d, %v; want %d, err %v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestParseOffset(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"1s", time.Second, false},
		{"1.5s", 1500 * time.Millisecond, false},
		{"72.5", 72500 * time.Millisecond, false},
		{"01:12.5", 72500 * time.Millisecond, false},
		{"1:00:00", time.Hour, false},
		{"", 0, true},
		{"1:75", 0, true},
		{"-3s", 0, true},
		{"soon", 0, true},
	}
	for _, tt := range tests {
		got, err := ParseOffset(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("ParseOffset(%q) = %v, %v; want %v, err %v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestPublishTargets(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {a: a.mov}
publish:
  to: [www, s3, shared]
  targets:
    www: {dir: "www/{name}"}
    s3: {s3: {bucket: video, prefix: "streams/{name}"}}
    shared: {s3: {bucket: video, prefix: all}}
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	tg := r.Publish.Targets
	if tg["www"].Dir != filepath.Join(dir, "www", "v") || !tg["www"].PerVideo {
		t.Errorf("www = %+v", tg["www"])
	}
	if tg["s3"].S3.Prefix != "streams/v/" || !tg["s3"].PerVideo {
		t.Errorf("s3 = %+v %+v", tg["s3"], tg["s3"].S3)
	}
	if tg["shared"].S3.Prefix != "all/" || tg["shared"].PerVideo {
		t.Errorf("shared = %+v %+v; a prefix without {name} must not be PerVideo", tg["shared"], tg["shared"].S3)
	}
}

func TestUpdateSidecar(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "v"+SidecarSuffix)
	write(t, path, `# Big Four, spring 2026
sources: {hdr: v.mov}
poster: {offset: 2s} # the light is best here
renditions:
  av1-480: {quality: 28}
  av1-4320: null
  h264-1080:
    quality: 18 # old
    bitrate: 4M
`)
	err := UpdateSidecar(path, map[string]string{"x": "ignored.mov"}, []RenditionUpdate{
		{Name: "av1-480", Quality: 31.5, Comment: "tuned: VMAF 95.1"},
		{Name: "av1-480", Quality: 26, Comment: "tuned: HDR VMAF 93.2", HDR: true},
		{Name: "h264-1080", Quality: 21, Bitrate: "2.4M", Comment: "tuned: VMAF 95.0"},
		{Name: "av1-1080", Quality: 33, Comment: "interpolated", TunedFor: "libsvtav1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	text := string(data)
	for _, want := range []string{"# Big Four, spring 2026", "# the light is best here", "quality: 31.5 # tuned: VMAF 95.1", "av1-4320: null"} {
		if !strings.Contains(text, want) {
			t.Errorf("sidecar lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "ignored.mov") {
		t.Errorf("existing sources were overwritten:\n%s", text)
	}

	write(t, filepath.Join(dir, "v.mov"), "")
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("reloading: %v\n%s", err, text)
	}
	checks := []struct {
		name    string
		quality float64
		bitrate string
	}{{"av1-480", 31.5, ""}, {"h264-1080", 21, "2.4M"}, {"av1-1080", 33, ""}}
	for _, c := range checks {
		rd := r.Renditions[c.name]
		if rd == nil || rd.Quality != c.quality || (c.bitrate != "" && rd.Bitrate != c.bitrate) {
			t.Errorf("%s = %+v, want quality %v bitrate %q", c.name, rd, c.quality, c.bitrate)
		}
	}
	if _, ok := r.Renditions["av1-4320"]; ok {
		t.Error("av1-4320 should still be deleted")
	}
	if got, want := r.Renditions["av1-1080"].TunedFor, "libsvtav1"; got != want {
		t.Errorf("av1-1080 tuned_for = %q, want %q:\n%s", got, want, text)
	}
	if got := r.Renditions["av1-480"].HDRQuality(); got != 26 {
		t.Errorf("av1-480 HDR quality = %g, want 26:\n%s", got, text)
	}
	if got := r.Renditions["h264-1080"].HDRQuality(); got != 21 {
		t.Errorf("h264-1080 HDR quality = %g, want its SDR 21", got)
	}

	// A new sidecar for an ad hoc video gets its sources.
	fresh := filepath.Join(dir, "w"+SidecarSuffix)
	if err := UpdateSidecar(fresh, map[string]string{"0": "w.mov"}, []RenditionUpdate{{Name: "av1-480", Quality: 30}}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "w.mov"), "")
	if r, err := (&Loader{}).Load(Video{Name: "w", Dir: dir}); err != nil || r.Sources["0"] != filepath.Join(dir, "w.mov") {
		t.Errorf("new sidecar: %+v, %v", r, err)
	}
}

func TestRenditionTuned(t *testing.T) {
	no, yes := false, true
	tests := []struct {
		r    *Rendition
		want bool
	}{
		{nil, true}, {&Rendition{}, true}, {&Rendition{Tune: &yes}, true}, {&Rendition{Tune: &no}, false}, {&Rendition{QualityFrom: "x"}, false},
	}
	for _, tt := range tests {
		if got := tt.r.Tuned(); got != tt.want {
			t.Errorf("%+v.Tuned() = %v, want %v", tt.r, got, tt.want)
		}
	}
}

// TestQualityFrom checks that quality_from follows a rendition defined
// in another layer, including its tuned value from the sidecar.
func TestQualityFrom(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, ProjectFile), `
renditions:
  av1-3240: {quality_from: av1-2160, quality_offset: 2}
  av1-4320: {quality_from: av1-3240, quality_offset: 1.5}
  av1-1440: {quality_from: av1-2160, quality_offset: -1}
`)
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
renditions:
  av1-2160: {quality: 35}
  av1-1440: {quality_from: ""}
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	// av1-1440 turned quality_from off, so it has the encoder's.
	for name, want := range map[string]float64{"av1-3240": 37, "av1-4320": 38.5, "av1-1440": 31} {
		if got := r.Renditions[name].Quality; got != want {
			t.Errorf("%s quality = %g, want %g", name, got, want)
		}
	}
	if r.Renditions["av1-3240"].Tuned() || !r.Renditions["av1-1440"].Tuned() {
		t.Error("tune should skip av1-3240, which follows av1-2160, and tune av1-1440, which turned it off")
	}
	out, err := yaml.Dump(r.Merged)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "quality: 37 # av1-2160 + 2") {
		t.Errorf("merged config doesn't show the computed quality:\n%s", out)
	}
}

func TestRenditionFollows(t *testing.T) {
	tests := []struct {
		r    *Rendition
		want string
	}{
		{nil, ""},
		{&Rendition{Quality: 30}, ""},
		{&Rendition{QualityFrom: "av1-2160", QualityOffset: 2}, "av1-2160 + 2"},
		{&Rendition{QualityFrom: "av1-2160", QualityOffset: -1.5}, "av1-2160 - 1.5"},
		{&Rendition{QualityFrom: "av1-2160"}, "av1-2160 + 0"},
	}
	for _, tt := range tests {
		if got := tt.r.Follows(); got != tt.want {
			t.Errorf("%+v.Follows() = %q, want %q", tt.r, got, tt.want)
		}
	}
}

func TestVMAFModelPaths(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
tune: {vmaf_model_2160: models/hdr_2160.json}
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.Tune.VMAFModel, BuiltinVMAFModel; got != want {
		t.Errorf("default vmaf_model = %q, want %q", got, want)
	}
	if got, want := r.Tune.VMAFModel2160, filepath.Join(dir, "models", "hdr_2160.json"); got != want {
		t.Errorf("vmaf_model_2160 = %q, want %q", got, want)
	}
}

// TestQualityFromHDR checks that a rendition following one with an HDR
// quality follows it in HDR too, with the same offset.
func TestQualityFromHDR(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
renditions:
  av1-2160: {quality: 35, hdr: {quality: 30}}
  av1-3240: {quality_from: av1-2160, quality_offset: 2, hdr: {quality: 99}}
  av1-1440: {quality: 33}
  av1-1080: {quality_from: av1-1440, quality_offset: 1, hdr: {quality: 99}}
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]float64{"av1-3240": 32, "av1-1080": 34} {
		if got := r.Renditions[name].HDRQuality(); got != want {
			t.Errorf("%s HDR quality = %g, want %g", name, got, want)
		}
	}
}

func TestTuneTarget(t *testing.T) {
	tu := Tune{TargetVMAF: 95, HDR: TuneHDR{TargetVMAF: 93}}
	tests := []struct {
		name string
		r    *Rendition
		hdr  bool
		want float64
	}{
		{"SDR default", nil, false, 95},
		{"HDR default", nil, true, 93},
		{"SDR rendition", &Rendition{TargetVMAF: 96}, false, 96},
		{"HDR over the rendition's SDR", &Rendition{TargetVMAF: 96}, true, 93},
		{"rendition HDR", &Rendition{TargetVMAF: 96, HDR: &RenditionHDR{TargetVMAF: 90}}, true, 90},
		{"rendition HDR, SDR encode", &Rendition{HDR: &RenditionHDR{TargetVMAF: 90}}, false, 95},
	}
	for _, tt := range tests {
		if got := tu.Target(tt.r, tt.hdr); got != tt.want {
			t.Errorf("%s: Target() = %g, want %g", tt.name, got, tt.want)
		}
	}
	// Without an HDR target, HDR follows the SDR ones.
	if got := (Tune{TargetVMAF: 95}).Target(&Rendition{TargetVMAF: 96}, true); got != 96 {
		t.Errorf("no HDR target: Target() = %g, want 96", got)
	}
}

func TestPresets(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, ProjectFile), `
encoders:
  h265: {extra_args: [-x265-params, aq-mode=3]}
`)
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
presets:
  svt-slow: {codec: libsvtav1, quality: 28, args: [-preset, "3"]}
encoders:
  h265: {preset: hevc-videotoolbox}
  av1: {preset: svt-slow}
renditions:
  h265-720: {quality: 55}
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}

	h265 := r.Encoders["h265"]
	if got, want := h265.Codec, "hevc_videotoolbox"; got != want {
		t.Errorf("h265 codec = %q, want %q", got, want)
	}
	if got, want := h265.QualityFlag, "-q:v"; got != want {
		t.Errorf("h265 quality_flag = %q, want the codec default %q", got, want)
	}
	if got, want := h265.ExtraArgs, []string{"-x265-params", "aq-mode=3"}; !slices.Equal(got, want) {
		t.Errorf("h265 extra_args = %q, want the project's %q, kept across the preset change", got, want)
	}
	if h265.CapBitrate {
		t.Error("h265 cap_bitrate = true; the VideoToolbox preset leaves it off")
	}
	if got, want := r.Encoders["h264"].Codec, "libx264"; got != want {
		t.Errorf("h264 codec = %q, want the default preset's %q", got, want)
	}

	for name, want := range map[string]float64{
		"h265-720":  55, // its own
		"h265-1080": 60, // hevc_videotoolbox's default
		"av1-1080":  28, // the sidecar's preset
		"h264-1080": 18, // x264-faster's
	} {
		if got := r.Renditions[name].Quality; got != want {
			t.Errorf("%s quality = %g, want %g", name, got, want)
		}
	}

	out, err := yaml.Dump(r.Merged)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"preset: hevc-videotoolbox", "codec: hevc_videotoolbox # default, preset hevc-videotoolbox", "quality_flag: -q:v # default for hevc_videotoolbox", "quality: 60 # encoder h265's"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("merged config doesn't show %q:\n%s", want, out)
		}
	}
	if strings.Contains(string(out), "x264-faster:") {
		t.Errorf("merged config shows the presets section:\n%s", out)
	}
}

func TestDeletedEncoderDropsRenditions(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, ProjectFile), `
encoders:
  h264: null
  av1: null
`)
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
encoders:
  av1: {preset: svtav1-p5}
renditions:
  av1-480: null
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	var got []string
	for _, name := range r.RenditionNames() {
		got = append(got, name)
	}
	// h264's go with it; av1's stay, since the sidecar defines it
	// again, except the one it deleted itself.
	want := []string{"av1-720", "av1-1080", "av1-1440", "av1-2160", "av1-3240", "av1-4320",
		"h265-480", "h265-720", "h265-1080", "h265-1440", "h265-2160"}
	if !slices.Equal(got, want) {
		t.Errorf("renditions = %v, want %v", got, want)
	}
}

// An encoder can search and render another setting than its codec's
// usual one, such as -b:v for VBR, given its scale.
func TestVBREncoder(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
encoders:
  h265:
    codec: libx265
    quality_flag: -b:v
    quality: 3000000
    cap_bitrate: false # the default h265's caps
    quality_scale:
      min: 1e5
      max: 5e7
      step: 0.05
      scale: log
      higher_is_better: true
      linked: [{flag: -maxrate, factor: 2}]
`)
	r, err := (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if got := r.Renditions["h265-1080"].Quality; got != 3000000 {
		t.Errorf("h265-1080 quality = %g, want the encoder's 3000000, not libx265's CRF", got)
	}
	e := r.Encoders["h265"]
	s, linked, ok := e.Scale()
	want := QualityScale{Flag: "-b:v", Min: 1e5, Max: 5e7, Step: 0.05, HigherIsBetter: true, Log: true}
	if !ok || s != want || len(linked) != 1 || linked[0] != (LinkedFlag{Flag: "-maxrate", Factor: 2}) {
		t.Errorf("Scale() = %+v, %v, %v; want %+v, [-maxrate x2], true", s, linked, ok, want)
	}
	if got := strings.Join(e.QualityArgs(3000000), " "); got != "-b:v 3000000 -maxrate 6000000" {
		t.Errorf("QualityArgs = %q", got)
	}

	// Without quality_scale, a setting the codec has no default for
	// has no range, and the codec's usual one keeps its defaults.
	if _, _, ok := (&Encoder{Codec: "libx265", QualityFlag: "-b:v"}).Scale(); ok {
		t.Error("libx265 -b:v with no quality_scale has a range")
	}
	if s, _, ok := (&Encoder{Codec: "libx265", QualityFlag: "-crf", QualityScale: &EncoderQuality{Step: 1}}).Scale(); !ok || s.Min != 10 || s.Max != 40 || s.Step != 1 {
		t.Errorf("libx265 -crf with step 1 = %+v, %v; want 10 to 40 by 1", s, ok)
	}
}

func TestEncoderQualityErrors(t *testing.T) {
	vbr := func(q EncoderQuality, capped bool) *Encoder {
		return &Encoder{Codec: "hevc_qsv", QualityFlag: "-b:v", CapBitrate: capped, QualityScale: &q}
	}
	ok := EncoderQuality{Min: 1e5, Max: 5e7, Step: 0.05, Scale: "log"}
	tests := []struct {
		name string
		e    *Encoder
		want string // "" for no error
	}{
		{"valid", vbr(ok, false), ""},
		{"no range", vbr(EncoderQuality{Step: 0.05, Scale: "log"}, false), "min < max"},
		{"bad scale", vbr(EncoderQuality{Min: 1, Max: 2, Step: 0.1, Scale: "exp"}, false), "linear or log"},
		{"log from zero", vbr(EncoderQuality{Min: 0, Max: 5e7, Step: 0.05, Scale: "log"}, false), "positive min"},
		{"log step too fine", vbr(EncoderQuality{Min: 1e5, Max: 5e7, Step: 0.001, Scale: "log"}, false), "at least"},
		{"capped -b:v", vbr(ok, true), "cap_bitrate"},
		{"capped -b:v without a scale", &Encoder{Codec: "hevc_qsv", QualityFlag: "-b:v", CapBitrate: true}, "cap_bitrate"},
		{"linked without factor", vbr(EncoderQuality{Min: 1e5, Max: 5e7, Step: 0.05, Scale: "log", Linked: []LinkedFlag{{Flag: "-maxrate"}}}, false), "positive factor"},
		{"linked quality flag", vbr(EncoderQuality{Min: 1e5, Max: 5e7, Step: 0.05, Scale: "log", Linked: []LinkedFlag{{Flag: "-b:v", Factor: 1}}}, false), "repeats"},
	}
	for _, tt := range tests {
		err := tt.e.validateQuality()
		switch {
		case tt.want == "" && err != nil:
			t.Errorf("%s: %v", tt.name, err)
		case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
			t.Errorf("%s: error %v, want one mentioning %q", tt.name, err, tt.want)
		}
	}
}

func TestToneMaps(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name string
		set  *bool
		want bool
	}{{"unset", nil, true}, {"true", &yes, true}, {"false", &no, false}} {
		if got := (&Encoder{ToneMap: tc.set}).ToneMaps(); got != tc.want {
			t.Errorf("%s: ToneMaps() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
