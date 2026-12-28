package main

import (
	"context"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/config"
)

// tree lists the files under dir.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A library gets a folder per video, with its SDR and HDR files, a
// poster for each, and an NFO, and new metadata doesn't encode again.
func TestLibrary(t *testing.T) {
	requireTools(t, "ffmpeg", "ffprobe")
	root := t.TempDir()
	src, enc := filepath.Join(root, "src"), filepath.Join(root, "enc")
	for _, d := range []string{src, enc} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put := func(path, s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	makeClip(t, filepath.Join(src, "20261221-canyon1.mov"))
	hdr := filepath.Join(src, "20261221-canyon1-hdr.mov")
	if out, err := exec.Command("ffmpeg", "-loglevel", "error", "-i", filepath.Join(src, "20261221-canyon1.mov"),
		"-vf", "setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc,format=yuv420p10le", "-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=error:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc",
		"-c:a", "copy", hdr).CombinedOutput(); err != nil {
		t.Fatalf("making an HDR clip: %v\n%s", err, out)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, f := range tree(t, src) {
		if err := os.Chtimes(filepath.Join(src, f), old, old); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(enc, "videoencoder.yaml"), `
source_dir: ../src
output: files
outdir: transcodes
streamdir: files
library: {nfo: true, artwork: true}
encoders:
  h264: null
  av1: null
  h265: null
  uhd: {codec: libx265, quality_flag: -crf, quality: 30, args: [-preset, ultrafast, -pix_fmt, yuv420p10le]}
renditions:
  uhd: {encoder: uhd, height: 2160, file: "{name_year}/{name_year} - {tone}.mp4", hdr: {quality: 20}}
`)
	o, err := parseArgs([]string{"--config", "", enc}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d, runs := testDeps(io.Discard)
	render := func() {
		t.Helper()
		if err := run(context.Background(), o, d); err != nil {
			t.Fatalf("render: %v", err)
		}
	}
	render()
	out := filepath.Join(enc, "files")
	n := "20261221-canyon1 (2026)"
	want := []string{n + "/" + n + " - HDR.jpg", n + "/" + n + " - HDR.mp4", n + "/" + n + " - SDR.jpg", n + "/" + n + " - SDR.mp4",
		n + "/background.jpg", n + "/movie.nfo", n + "/poster.jpg"}
	if got := tree(t, out); !slices.Equal(got, want) {
		t.Fatalf("files = %q, want %q", got, want)
	}
	if got := streams(t, filepath.Join(out, n, "poster.jpg")); got != "mjpeg 1000x1500" {
		t.Errorf("poster.jpg = %q", got)
	}
	info, _ := os.ReadFile(filepath.Join(out, n, "movie.nfo"))
	if !strings.Contains(string(info), "<title>Canyon 1</title>") {
		t.Errorf("movie.nfo has no title from the name:\n%s", info)
	}

	// New metadata moves and rewrites files, without encoding.
	before := runs.calls["ffmpeg"]
	put(filepath.Join(src, "metadata.yaml"), "20261221-canyon1: {tags: [snow & ice], date: 2025-12-21}\n")
	render()
	if got := runs.calls["ffmpeg"]; got != before {
		t.Errorf("new metadata ran ffmpeg %d times", got-before)
	}
	if entries, _ := os.ReadDir(out); len(entries) != 1 || entries[0].Name() != "20261221-canyon1 (2025)" {
		t.Errorf("folders = %v, want only the one with the new year", entries)
	}
	info, _ = os.ReadFile(filepath.Join(out, "20261221-canyon1 (2025)", "movie.nfo"))
	for _, w := range []string{"<genre>snow &amp; ice</genre>", "<tag>snow &amp; ice</tag>", "<premiered>2025-12-21</premiered>", "<year>2025</year>"} {
		if !strings.Contains(string(info), w) {
			t.Errorf("movie.nfo lacks %s:\n%s", w, info)
		}
	}

	// Without the SDR source, the images are tone-mapped from HDR.
	if err := os.Remove(filepath.Join(src, "20261221-canyon1.mov")); err != nil {
		t.Fatal(err)
	}
	render()
	files := tree(t, out)
	if len(files) != 5 || slices.ContainsFunc(files, func(f string) bool { return strings.Contains(f, "SDR") }) {
		t.Errorf("files with only an HDR source = %q", files)
	}
}

func TestNFOLocation(t *testing.T) {
	r := &config.Resolved{Name: "baker5"}
	r.Metadata = config.Metadata{Tags: []string{"river"}, Country: "US", State: "Washington", County: "Whatcom", Season: "fall"}
	for _, tc := range []struct{ plot, want string }{
		{"", "<plot>Whatcom County, Washington, US</plot>"},
		{"A river.\n", "<plot>A river.&#xA;&#xA;Whatcom County, Washington, US</plot>"},
	} {
		r.Metadata.Plot = tc.plot
		b, err := nfo(r)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range []string{tc.want, "<country>US</country>", "<genre>river</genre>", "<genre>Fall</genre>", "<genre>Whatcom County</genre>", "<tag>Washington</tag>"} {
			if !strings.Contains(string(b), w) {
				t.Errorf("movie.nfo lacks %s:\n%s", w, b)
			}
		}
	}
}
