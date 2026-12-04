package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scottlaird/videoencoder/internal/cluster/master"
	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
	"github.com/scottlaird/videoencoder/internal/progress"
	"github.com/scottlaird/videoencoder/internal/state"
)

func TestMatchesStage(t *testing.T) {
	for _, tc := range []struct {
		glob, slot string
		want       bool
	}{
		{"av1-*", "fast:main/av1-1080", true},
		{"main/av1-1080", "fast:main/av1-1080", true},
		{"full:*", "fast:main/av1-1080", false},
		{"fast:av1-*", "fast:main/av1-1080", true},
		{"f*:main/av1-*", "fast:main/av1-1080", true},
		{"av1-*", "main/av1-1080", true},
		{"poster/*", "poster/jpg-320", true},
	} {
		if got := matches(tc.glob, tc.slot); got != tc.want {
			t.Errorf("matches(%q, %q) = %v, want %v", tc.glob, tc.slot, got, tc.want)
		}
	}
}

// chooseEncodes keeps the preferred stage's encode in each slot, the
// smaller on a tie, and every keep: all encode.
func TestChooseEncodes(t *testing.T) {
	dir := t.TempDir()
	file := func(name string, size int) *ffmpeg.Job {
		t.Helper()
		path := filepath.Join(dir, name)
		if size >= 0 {
			if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return &ffmpeg.Job{Output: path, Slot: name}
	}
	stage := func(name string, index, pref int, jobs map[*ffmpeg.Job]rendition) *stageRun {
		b := &built{info: jobs, perSource: [][]*ffmpeg.Job{nil}}
		for j := range jobs {
			b.perSource[0] = append(b.perSource[0], j)
		}
		return &stageRun{stage: &config.Stage{Name: name}, index: index, pref: pref, b: b}
	}
	fast1080, fast480, fastKeep := file("fast-1080", 100), file("fast-480", 50), file("fast-keep", 10)
	full1080, full480, fullKeep, full720 := file("full-1080", 200), file("full-480", 40), file("full-keep", 20), file("full-720", -1)
	other := file("other-480", 30)
	stages := []*stageRun{
		stage("fast", 0, 1, map[*ffmpeg.Job]rendition{
			fast1080: {slot: "main/av1-1080"}, fast480: {slot: "main/av1-480"}, fastKeep: {slot: "main/av1-240", keep: true},
		}),
		stage("full", 1, 2, map[*ffmpeg.Job]rendition{
			full1080: {slot: "main/av1-1080"}, full480: {slot: "main/av1-480"}, fullKeep: {slot: "main/av1-240", keep: true},
			full720: {slot: "main/av1-720"}, // not built yet
		}),
		stage("other", 2, 2, map[*ffmpeg.Job]rendition{other: {slot: "main/av1-480"}}),
	}
	chosen, lost := chooseEncodes(stages)
	names := func(cs []candidate) map[string]bool {
		m := map[string]bool{}
		for _, c := range cs {
			m[c.j.Slot] = true
		}
		return m
	}
	want := map[string]bool{"full-1080": true, "other-480": true, "fast-keep": true, "full-keep": true}
	if got := names(chosen); len(got) != len(want) || !got["full-1080"] || !got["other-480"] || !got["fast-keep"] || !got["full-keep"] {
		t.Errorf("chosen = %v, want %v", got, want)
	}
	if got := names(lost); len(got) != 3 || !got["fast-1080"] || !got["fast-480"] || !got["full-480"] {
		t.Errorf("lost = %v, want fast-1080, fast-480 and full-480", got)
	}
}

// oneBatch is a splitter that never splits, for running a render the
// way a cluster does, with everything at once, on this host.
type oneBatch struct{}

func (oneBatch) Split(ctx context.Context, s master.Stage) [][]int {
	all := make([]int, len(s.Outputs))
	for i := range all {
		all[i] = i
	}
	return [][]int{all}
}

// TestPipelineEndToEnd renders a two-stage pipeline with real ffmpeg:
// the full stage's encodes replace the fast stage's, keep: all keeps
// both, and a second run builds nothing.
func TestPipelineEndToEnd(t *testing.T) {
	testPipeline(t, false)
}

// In a cluster, the stages overlap; after: makes full wait for fast.
func TestPipelineConcurrent(t *testing.T) {
	testPipeline(t, true)
}

func testPipeline(t *testing.T, cluster bool) {
	requireTools(t, "ffmpeg", "ffprobe", "packager")
	dir := t.TempDir()
	makeClip(t, filepath.Join(dir, "clip.mov"))
	if err := os.WriteFile(filepath.Join(dir, "clip.video.yaml"), []byte(`
sources: {main: clip.mov}
encoders: {h265: null}
renditions: {h264-480: null, h264-720: null, h264-1080: null, av1-480: null, av1-720: null,
  av1-1080: null, av1-1440: null, av1-2160: null, av1-3240: null, av1-4320: null,
  h264-240: {encoder: h264, height: 240}, av1-240: {encoder: av1, height: 240},
  av1-120: {encoder: av1, height: 120, keep: all}}
thumbnails: {enabled: false}
profiles:
  fast:
    encoders:
      av1: {preset: svtav1-p5, args: [-preset, "12", -pix_fmt, yuv420p10le]}
pipelines:
  default:
    stages:
      - {name: fast, profile: fast, renditions: ["av1-*"]}
      - {name: full, after: fast}
publish:
  to: [www]
  targets: {www: {dir: "www/{name}"}}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err := parseArgs([]string{"--config", "", dir}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := testDeps(io.Discard)
	if cluster {
		d.cluster = oneBatch{}
	}
	rec := &recorder{}
	if err := run(progress.WithReporter(context.Background(), rec), o, d); err != nil {
		t.Fatalf("render: %v", err)
	}
	transcodes := filepath.Join(dir, "transcodes", "clip")
	count := func(pattern string) int {
		m, _ := filepath.Glob(filepath.Join(transcodes, pattern))
		return len(m)
	}
	if n := count("av1-240.main.*.mp4"); n != 1 {
		t.Errorf("%d av1-240 encodes left, want only the full stage's", n)
	}
	if n := count("av1-120.main.*.mp4"); n != 2 {
		t.Errorf("%d av1-120 encodes, want both stages' (keep: all)", n)
	}
	mpd, err := os.ReadFile(filepath.Join(dir, "stream", "clip", "dash.mpd"))
	if err != nil {
		t.Fatal(err)
	}
	// h264-240, full's av1-240, and both av1-120s; plus the audio.
	if n := strings.Count(string(mpd), "<Representation"); n != 5 {
		t.Errorf("dash.mpd has %d representations, want 4 video and the audio:\n%s", n, mpd)
	}
	tasks := map[string]progress.Task{}
	for _, task := range rec.state("clip").Tasks {
		tasks[task.Name] = task
	}
	for _, name := range []string{"fast:main/av1-240", "full:main/av1-240", "package fast", "publish fast", "package full", "publish full"} {
		if tasks[name].Status != progress.Done {
			t.Errorf("task %s = %+v, want done", name, tasks[name])
		}
	}
	m, err := state.Load(transcodes, "clip")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Entries["fast:main/av1-240"]; ok {
		t.Error("the manifest still records fast's av1-240, which lost its slot")
	}

	// Again: nothing to build, and fast's lost encode isn't redone.
	var out bytes.Buffer
	o.mode = "plan"
	d.stdout = &out
	if err := run(context.Background(), o, d); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# stage fast (profile fast, preference 1):", "stage full's encode is preferred", "# stage full (profile none, preference 2, after fast):"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "build: ") {
		t.Errorf("plan after a full render builds something:\n%s", out.String())
	}
	o.mode = "render"
	rec = &recorder{}
	if err := run(progress.WithReporter(context.Background(), rec), o, d); err != nil {
		t.Fatal(err)
	}
	for _, task := range rec.state("clip").Tasks {
		if strings.Contains(task.Name, ":") && task.Status != progress.Skipped {
			t.Errorf("second run: %s = %+v, want skipped", task.Name, task)
		}
	}
	if n := count("av1-240.main.*.mp4"); n != 1 {
		t.Errorf("second run left %d av1-240 encodes", n)
	}

	o.pipeline = "nope"
	if err := run(context.Background(), o, d); err == nil || !strings.Contains(err.Error(), `no pipeline "nope"`) {
		t.Errorf("--pipeline nope = %v", err)
	}
}

// Two stages with the same settings for a rendition build one file,
// which the stream keeps when the earlier stage's slot loses.
func TestPipelineSharedEncode(t *testing.T) {
	requireTools(t, "ffmpeg", "ffprobe", "packager")
	dir := t.TempDir()
	makeClip(t, filepath.Join(dir, "clip.mov"))
	if err := os.WriteFile(filepath.Join(dir, "clip.video.yaml"), []byte(`
sources: {main: clip.mov}
encoders: {h265: null, av1: null}
renditions: {h264-480: null, h264-720: null, h264-1080: null, h264-240: {encoder: h264, height: 240}}
thumbnails: {enabled: false}
pipelines:
  default:
    stages:
      - {name: a}
      - {name: b}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err := parseArgs([]string{"--config", "", dir}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := testDeps(io.Discard)
	rec := &recorder{}
	if err := run(progress.WithReporter(context.Background(), rec), o, d); err != nil {
		t.Fatalf("render: %v", err)
	}
	tasks := map[string]progress.Task{}
	for _, task := range rec.state("clip").Tasks {
		tasks[task.Name] = task
	}
	if task := tasks["b:main/h264-240"]; task.Status != progress.Skipped || task.Detail != "built by stage a" {
		t.Errorf("b's h264-240 = %+v, want skipped as built by stage a", task)
	}
	transcodes := filepath.Join(dir, "transcodes", "clip")
	if m, _ := filepath.Glob(filepath.Join(transcodes, "h264-240.main.*.mp4")); len(m) != 1 {
		t.Fatalf("h264-240 encodes = %q, want the one both stages share", m)
	}
	m, err := state.Load(transcodes, "clip")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Entries["b:main/h264-240"]; !ok {
		t.Errorf("the manifest doesn't record b's h264-240: %v", m.Entries)
	}
}
