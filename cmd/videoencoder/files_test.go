package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/master"
	"github.com/scottlaird/videoencoder/internal/probe"
	"github.com/scottlaird/videoencoder/internal/progress"
)

const filesVideo = `
sources: {main: clip.mov}
output: files
streamdir: Hyperdeck
encoders: {h265: null, av1: null}
renditions:
  h264-480: null
  h264-720: null
  h264-1080: null
  hd: {encoder: h264, height: 240, file: "{name}.HD.mov"}
  small: {encoder: h264, height: 120}
`

// A files output puts one file per rendition, with its audio, in
// streamdir, as links to its encodes, and nothing else.
func TestFilesRender(t *testing.T) {
	requireTools(t, "ffmpeg", "ffprobe")
	dir := t.TempDir()
	makeClip(t, filepath.Join(dir, "clip.mov"))
	sidecar := filepath.Join(dir, "clip.video.yaml")
	if err := os.WriteFile(sidecar, []byte(filesVideo), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err := parseArgs([]string{"--config", "", dir}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d, runs := testDeps(io.Discard)
	rec := &recorder{}
	if err := run(progress.WithReporter(context.Background(), rec), o, d); err != nil {
		t.Fatalf("render: %v", err)
	}
	out := filepath.Join(dir, "Hyperdeck")
	hd := filepath.Join(out, "clip.HD.mov")
	if got := streams(t, hd); got != "h264 320x240,aac" {
		t.Errorf("clip.HD.mov streams = %q, want h264 at 240p and aac", got)
	}
	if got := streams(t, filepath.Join(out, "clip.small.mp4")); got != "h264 160x120,aac" {
		t.Errorf("clip.small.mp4 streams = %q", got)
	}
	encodes, _ := filepath.Glob(filepath.Join(dir, "transcodes", "clip", "hd.main.*.mov"))
	if len(encodes) != 1 || !sameFile(t, encodes[0], hd) {
		t.Errorf("clip.HD.mov isn't a link to its encode %v", encodes)
	}
	entries, _ := os.ReadDir(out)
	if len(entries) != 2 {
		t.Errorf("%s holds %d entries, want the two files", out, len(entries))
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "transcodes", "clip", "poster-*")); len(m) != 0 {
		t.Errorf("made posters %v for a files output", m)
	}
	tasks := map[string]progress.Task{}
	for _, task := range rec.state("clip").Tasks {
		tasks[task.Name] = task
	}
	if tasks["files"].Status != progress.Done {
		t.Errorf("files task = %+v", tasks["files"])
	}
	if _, ok := tasks["posters"]; ok {
		t.Error("a files output reported a posters task")
	}

	// Renaming a file moves it without encoding again.
	if err := os.WriteFile(sidecar, []byte(strings.Replace(filesVideo, "{name}.HD.mov", "HD/{name}.mov", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	var plan bytes.Buffer
	o.mode, d.stdout = "plan", &plan
	if err := run(context.Background(), o, d); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "main/hd 320x240 as HD/clip.mov -> hd.main.") {
		t.Errorf("plan doesn't show the file:\n%s", plan.String())
	}
	before := runs.calls["ffmpeg"]
	o.mode = "render"
	if err := run(context.Background(), o, d); err != nil {
		t.Fatal(err)
	}
	if runs.calls["ffmpeg"] != before {
		t.Errorf("renaming a file ran ffmpeg %d more times", runs.calls["ffmpeg"]-before)
	}
	if _, err := os.Stat(hd); err == nil {
		t.Error("the file under its old name is still there")
	}
	if !sameFile(t, encodes[0], filepath.Join(out, "HD", "clip.mov")) {
		t.Error("HD/clip.mov isn't the encode")
	}
}

// Stages of a files output compete for each file, as for a stream's
// slot: the full stage's encode replaces the fast one's.
func TestFilesPipeline(t *testing.T) {
	requireTools(t, "ffmpeg", "ffprobe")
	dir := t.TempDir()
	makeClip(t, filepath.Join(dir, "clip.mov"))
	if err := os.WriteFile(filepath.Join(dir, "clip.video.yaml"), []byte(filesVideo+`
profiles:
  fast:
    encoders:
      h264: {preset: x264-faster, args: [-preset, ultrafast, -pix_fmt, yuv420p]}
pipelines:
  default:
    stages:
      - {name: fast, profile: fast, renditions: [hd]}
      - {name: full, after: fast}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err := parseArgs([]string{"--config", "", dir}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := testDeps(io.Discard)
	if err := run(context.Background(), o, d); err != nil {
		t.Fatalf("render: %v", err)
	}
	encodes, _ := filepath.Glob(filepath.Join(dir, "transcodes", "clip", "hd.main.*.mov"))
	if len(encodes) != 1 {
		t.Fatalf("hd encodes left = %v, want only the full stage's", encodes)
	}
	if !sameFile(t, encodes[0], filepath.Join(dir, "Hyperdeck", "clip.HD.mov")) {
		t.Error("clip.HD.mov isn't the full stage's encode")
	}
}

// streams lists a file's streams as "codec WxH" or "codec".
func streams(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,width,height", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var s []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(strings.TrimRight(line, ","), ",")
		if len(f) == 3 {
			s = append(s, f[0]+" "+f[1]+"x"+f[2])
		} else {
			s = append(s, f[0])
		}
	}
	return strings.Join(s, ",")
}

func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	sa, err := os.Stat(a)
	if err != nil {
		return false
	}
	sb, err := os.Stat(b)
	return err == nil && os.SameFile(sa, sb)
}

// A files output is delivered by linking its files to a directory and
// by running one of the host's commands.
func TestFilesDelivery(t *testing.T) {
	requireTools(t, "ffmpeg", "ffprobe")
	dir := t.TempDir()
	makeClip(t, filepath.Join(dir, "clip.mov"))
	global := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(global, []byte(`
commands:
  record:
    argv: [/bin/sh, -c, 'cd {dir} && printf "%s\n" "$@" > {out}', sh, "{name}", "{files}"]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "delivered.txt")
	plex := filepath.Join(dir, "plex")
	if err := os.WriteFile(filepath.Join(dir, "clip.video.yaml"), []byte(filesVideo+`
publish:
  to: [plex, deck]
  targets:
    plex: {link: `+plex+`}
    deck: {command: {name: record, params: {out: `+log+`}}}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err := parseArgs([]string{"--config", global, dir}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := testDeps(io.Discard)
	if err := run(context.Background(), o, d); err != nil {
		t.Fatalf("render: %v", err)
	}
	out := filepath.Join(dir, "Hyperdeck")
	for _, f := range []string{"clip.HD.mov", "clip.small.mp4"} {
		if !sameFile(t, filepath.Join(out, f), filepath.Join(plex, f)) {
			t.Errorf("plex/%s isn't a link to the file", f)
		}
	}
	got, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := "clip\n" + filepath.Join(out, "clip.HD.mov") + "\n" + filepath.Join(out, "clip.small.mp4") + "\n"
	if string(got) != want {
		t.Errorf("the command was given\n%s\nwant\n%s", got, want)
	}

	// Without the command, nothing is encoded.
	os.WriteFile(global, []byte("{}\n"), 0o644)
	d, runs := testDeps(io.Discard)
	o.rebuild = "*"
	if err := run(context.Background(), o, d); err == nil || !strings.Contains(err.Error(), `no command "record"`) {
		t.Errorf("render without the command = %v", err)
	}
	if runs.calls["ffmpeg"] != 0 {
		t.Errorf("ran ffmpeg %d times before finding the command missing", runs.calls["ffmpeg"])
	}
}

// A source_dir's files are each rendered with no config of their own:
// an SDR-only encoder ignores a pair's HDR file and tone-maps one with
// no SDR version, and a file that can't be read stops nothing else.
func TestSourceDirRender(t *testing.T) {
	requireTools(t, "ffmpeg", "ffprobe")
	root := t.TempDir()
	src, enc := filepath.Join(root, "src"), filepath.Join(root, "enc")
	for _, d := range []string{src, enc} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	makeClip(t, filepath.Join(src, "pair.mov"))
	makeHDRClip(t, filepath.Join(src, "pair-hdr.mov"))
	makeHDRClip(t, filepath.Join(src, "hdronly.mov"))
	if err := os.WriteFile(filepath.Join(src, "broken.mov"), []byte("not a movie"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	sources, _ := os.ReadDir(src)
	for _, e := range sources {
		if err := os.Chtimes(filepath.Join(src, e.Name()), old, old); err != nil {
			t.Fatal(err)
		}
	}
	project := `
source_dir: ../src
output: files
outdir: transcodes
streamdir: files
encoders: {h264: null, h265: null, av1: null, hd: {codec: libx264, sdr_only: true, args: [-pix_fmt, yuv420p]}}
renditions:
  hd: {encoder: hd, height: 240, file: "{name}.HD.mov"}
`
	if err := os.WriteFile(filepath.Join(enc, "videoencoder.yaml"), []byte(project), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err := parseArgs([]string{"--config", "", enc}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	render := func() int {
		t.Helper()
		d, runs := testDeps(io.Discard)
		err := run(context.Background(), o, d)
		if err == nil || !strings.Contains(err.Error(), "broken") || strings.Contains(err.Error(), "pair") {
			t.Errorf("render = %v, want an error for broken only", err)
		}
		return len(runs.calls)
	}
	render()
	files, _ := filepath.Glob(filepath.Join(enc, "files", "*"))
	want := []string{filepath.Join(enc, "files", "hdronly.HD.mov"), filepath.Join(enc, "files", "pair.HD.mov")}
	if !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
	for _, f := range files {
		vd, err := probe.FFProbe{}.Probe(context.Background(), f)
		if err != nil || vd.Tone() != probe.SDR {
			t.Errorf("%s is %v (%v), want SDR", f, vd.Tone(), err)
		}
	}
	if after, _ := os.ReadDir(src); len(after) != len(sources) {
		t.Errorf("the source folder has %d files, want the original %d", len(after), len(sources))
	}
	if n := render(); n != 0 {
		t.Errorf("a second render ran ffmpeg %d times, want 0", n)
	}
}

// Commands with once run after the last video, one time per distinct
// command, whatever fails: a video, or another command. Every file is
// there by then, even with a pipeline, whose stages each publish.
func TestDeliveryOnce(t *testing.T) {
	requireTools(t, "ffmpeg", "ffprobe")
	for _, pipeline := range []string{"", "pipelines: {default: {stages: [{name: first}, {name: second}]}}"} {
		root := t.TempDir()
		src, enc := filepath.Join(root, "src"), filepath.Join(root, "enc")
		log, global := filepath.Join(root, "log"), filepath.Join(root, "config.yaml")
		writeAll := func(files map[string]string) {
			t.Helper()
			for p, s := range files {
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		writeAll(map[string]string{
			filepath.Join(src, "broken.mov"): "not a movie",
			global: `
commands:
  mirror: {argv: [/bin/sh, -c, 'echo {host} $(ls {dir}) >> ` + log + `; test {host} != off']}
`,
			filepath.Join(enc, "videoencoder.yaml"): `
source_dir: ../src
output: files
outdir: transcodes
streamdir: files
encoders: {h264: null, h265: null, av1: null, hd: {codec: libx264, args: [-pix_fmt, yuv420p]}}
renditions: {hd: {encoder: hd, height: 120, file: "{name}.mov"}}
` + pipeline + `
publish:
  to: [off, deck, same]
  targets:
    off: {command: {name: mirror, once: true, params: {host: "off"}}}
    deck: {command: {name: mirror, once: true, params: {host: deck}}}
    same: {command: {name: mirror, once: true, params: {host: deck}}}
`,
		})
		makeClip(t, filepath.Join(src, "a.mov"))
		makeClip(t, filepath.Join(src, "z.mov"))
		old := time.Now().Add(-48 * time.Hour)
		for _, f := range []string{"a", "broken", "z"} {
			if err := os.Chtimes(filepath.Join(src, f+".mov"), old, old); err != nil {
				t.Fatal(err)
			}
		}
		o, err := parseArgs([]string{"--config", global, enc}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		d, _ := testDeps(io.Discard)
		rec := &recorder{}
		err = run(progress.WithReporter(context.Background(), rec), o, d)
		if err == nil || !strings.Contains(err.Error(), "broken") || !strings.Contains(err.Error(), `publish target "off"`) {
			t.Errorf("run() = %v, want errors for the broken video and the off target", err)
		}
		got, _ := os.ReadFile(log)
		if want := "off a.mov z.mov\ndeck a.mov z.mov\n"; string(got) != want {
			t.Errorf("with %q, the commands logged\n%swant\n%s", pipeline, got, want)
		}
		if n := len(rec.state(allVideos).Tasks); n != 2 {
			t.Errorf("reported %d deliveries, want 2", n)
		}
	}
}

// wholeSplit is a splitter that never splits.
type wholeSplit struct{}

func (wholeSplit) Split(ctx context.Context, s master.Stage) [][]int {
	all := make([]int, len(s.Outputs))
	for i := range all {
		all[i] = i
	}
	return [][]int{all}
}

// On a cluster, a folder's videos render at once, sharing an outdir and
// streamdir.
func TestFilesAtOnce(t *testing.T) {
	requireTools(t, "ffmpeg", "ffprobe")
	root := t.TempDir()
	src, enc := filepath.Join(root, "src"), filepath.Join(root, "enc")
	for _, d := range []string{src, enc} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	var want []string
	for i, n := range []string{"a", "b", "c", "d"} {
		clip := filepath.Join(src, n+".mov")
		makeClip(t, clip)
		// Alike but for this, they'd be one source, with one encode.
		mtime := old.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(clip, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		want = append(want, "HD/"+n+".mov")
	}
	config := strings.NewReplacer("sources: {main: clip.mov}", "source_dir: ../src\noutdir: transcodes",
		"{name}.HD.mov", "HD/{name}.mov", "  small: {encoder: h264, height: 120}\n", "").Replace(filesVideo)
	if err := os.WriteFile(filepath.Join(enc, "videoencoder.yaml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err := parseArgs([]string{"--config", "", enc}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := testDeps(io.Discard)
	d.cluster = wholeSplit{}
	if err := run(context.Background(), o, d); err != nil {
		t.Fatalf("render: %v", err)
	}
	if got := tree(t, filepath.Join(enc, "Hyperdeck")); !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// With tone_map: false, a video that's only in HDR is skipped without
// failing, in a render, a publish or a plan, while one with an SDR
// source is made. A video's own config can tone-map it anyway, and
// skipping it again deletes that render.
func TestFilesSkipHDROnly(t *testing.T) {
	requireTools(t, "ffmpeg", "ffprobe")
	const pipeline = `
profiles: {fast: {}}
pipelines: {default: {stages: [{name: fast, profile: fast}, {name: full, after: fast}]}}
`
	for _, tc := range []struct{ name, extra string }{{"plain", ""}, {"pipeline", pipeline}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			makeHDRClip(t, filepath.Join(dir, "only-hdr.mov"))
			makeHDRClip(t, filepath.Join(dir, "both-hdr.mov"))
			makeClip(t, filepath.Join(dir, "both-sdr.mov"))
			write := func(name, text string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write("videoencoder.yaml", `
output: files
streamdir: out
encoders: {h265: null, av1: null, h264: {tone_map: false}}
renditions:
  h264-480: null
  h264-720: null
  h264-1080: null
  hd: {encoder: h264, height: 240, file: "{name}.mov"}
publish:
  to: [copy]
  targets: {copy: {dir: published}}
`+tc.extra)
			write("only.video.yaml", "sources: {main: only-hdr.mov}\n")
			write("both.video.yaml", "sources: {hdr: both-hdr.mov, sdr: both-sdr.mov}\n")
			o, err := parseArgs([]string{"--config", "", dir}, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			d, _ := testDeps(io.Discard)
			check := func(when string, want ...string) {
				t.Helper()
				var got []string
				entries, _ := os.ReadDir(filepath.Join(dir, "out"))
				for _, e := range entries {
					got = append(got, e.Name())
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s: files = %q, want %q", when, got, want)
				}
			}
			render := func() {
				t.Helper()
				rec := &recorder{}
				if err := run(progress.WithReporter(context.Background(), rec), o, d); err != nil {
					t.Fatalf("%s: %v", o.mode, err)
				}
				if v := rec.state("only"); v.Status != progress.Done {
					t.Errorf("%s: skipped video's status = %v, want done", o.mode, v.Status)
				}
			}

			render()
			check("skipped", "both.mov")
			o.mode = "publish"
			render()
			var plan bytes.Buffer
			o.mode, d.stdout = "plan", &plan
			if err := run(context.Background(), o, d); err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(plan.String(), "# skipped: "); got != 1 {
				t.Errorf("plan says %d videos are skipped, want 1:\n%s", got, plan.String())
			}

			o.mode = "render"
			write("only.video.yaml", "sources: {main: only-hdr.mov}\nencoders: {h264: {tone_map: true}}\n")
			render()
			check("tone-mapped", "both.mov", "only.mov")
			write("only.video.yaml", "sources: {main: only-hdr.mov}\n")
			render()
			check("skipped again", "both.mov")
			if m, _ := filepath.Glob(filepath.Join(dir, "transcodes", "only", "*.mov")); len(m) != 0 {
				t.Errorf("encodes left after skipping: %q", m)
			}
		})
	}
}
