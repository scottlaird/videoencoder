package config

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeSources makes empty source files in dir, last modified an hour
// ago.
func writeSources(t *testing.T, dir string, names ...string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	for _, n := range names {
		p := filepath.Join(dir, n)
		write(t, p, "")
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
}

func names(videos []Video) []string {
	var out []string
	for _, v := range videos {
		out = append(out, v.Name)
	}
	return out
}

func TestSplitSourceName(t *testing.T) {
	for _, tc := range []struct{ stem, name, label string }{
		{"canyon1", "canyon1", "main"},
		{"canyon1-sdr", "canyon1", "sdr"},
		{"canyon1-hdr", "canyon1", "hdr"},
		{"bigfour-HDR", "bigfour", "hdr"},
		{"canyon1-hdr-8k", "canyon1-hdr-8k", "main"},
		{"canyonhdr", "canyonhdr", "main"},
		{"-hdr", "-hdr", "main"},
	} {
		if name, label := splitSourceName(tc.stem); name != tc.name || label != tc.label {
			t.Errorf("splitSourceName(%q) = %q, %q, want %q, %q", tc.stem, name, label, tc.name, tc.label)
		}
	}
}

func TestSourceDir(t *testing.T) {
	root := t.TempDir()
	src, enc := filepath.Join(root, "Backgrounds"), filepath.Join(root, "encodes")
	writeSources(t, src, "a.mov", "a-hdr.mov", "b.MP4", "c-HDR.mov", "._a.mov", "Makefile", "sub/d.mov")
	for _, kind := range []string{"hyperdeck", "plex"} {
		write(t, filepath.Join(enc, kind, ProjectFile), "source_dir: ../../Backgrounds\noutdir: "+kind+"-out\n")
	}
	write(t, filepath.Join(enc, "plex", "a"+SidecarSuffix), "sources: {hdr: null}\nposter: {offset: 3s}\n")

	videos, err := Discover(enc)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(videos), []string{"a", "b", "c", "a", "b", "c"}; !slices.Equal(got, want) {
		t.Fatalf("Discover() = %v, want %v", got, want)
	}

	load := func(kind, name string) *Resolved {
		t.Helper()
		r, err := (&Loader{}).Load(Video{Name: name, Dir: filepath.Join(enc, kind)})
		if err != nil {
			t.Fatalf("Load(%s/%s) = %v", kind, name, err)
		}
		return r
	}
	for _, tc := range []struct {
		kind, name string
		want       map[string]string
	}{
		{"hyperdeck", "a", map[string]string{"main": "a.mov", "hdr": "a-hdr.mov"}},
		{"hyperdeck", "b", map[string]string{"main": "b.MP4"}},
		{"hyperdeck", "c", map[string]string{"hdr": "c-HDR.mov"}},
		{"plex", "a", map[string]string{"main": "a.mov"}}, // the sidecar drops hdr
	} {
		got := load(tc.kind, tc.name).Sources
		want := map[string]string{}
		for l, f := range tc.want {
			want[l] = filepath.Join(src, f)
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s/%s sources = %v, want %v", tc.kind, tc.name, got, want)
		}
	}
	if got, want := load("plex", "b").Outdir, filepath.Join(enc, "plex", "plex-out"); got != want {
		t.Errorf("outdir = %q, want %q", got, want)
	}
}

func TestSourceDirSkips(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	writeSources(t, src, "ok.mov", "twice.mov", "twice.mp4", "busy.mov")
	write(t, filepath.Join(src, "busy-hdr.mov"), "") // modified now
	write(t, filepath.Join(root, "enc", ProjectFile), "source_dir: ../src\n")
	write(t, filepath.Join(root, "enc", "busy"+SidecarSuffix), "poster: {offset: 3s}\n")

	videos, err := Discover(filepath.Join(root, "enc"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(videos), []string{"ok"}; !slices.Equal(got, want) {
		t.Errorf("Discover() = %v, want %v", got, want)
	}
	_, err = (&Loader{}).Load(Video{Name: "twice", Dir: filepath.Join(root, "enc")})
	if err == nil || !strings.Contains(err.Error(), "twice.mov and twice.mp4") {
		t.Errorf("Load(twice) = %v, want both files named", err)
	}
}

func TestSettling(t *testing.T) {
	now := time.Now()
	old, src := filepath.Join(t.TempDir(), "v-hdr.mov"), filepath.Join(t.TempDir(), "v.mov")
	write(t, old, "")
	write(t, src, "")
	if err := os.Chtimes(old, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		age  time.Duration
		want bool
	}{{0, true}, {time.Minute, true}, {-10 * time.Second, true}, {3 * time.Minute, false}, {-24 * time.Hour, false}} {
		if err := os.Chtimes(src, now.Add(-tc.age), now.Add(-tc.age)); err != nil {
			t.Fatal(err)
		}
		v := &scanned{sources: map[string]string{MainSource: src, HDRSource: old}}
		if got, err := v.settling(now); got != tc.want || err != nil {
			t.Errorf("settling, changed %v ago = %v, %v, want %v", tc.age, got, err, tc.want)
		}
	}
}

func TestSourceDirErrors(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "gone", ProjectFile), "source_dir: nowhere\n")
	if _, err := Discover(filepath.Join(dir, "gone")); err == nil || !strings.Contains(err.Error(), "source_dir") {
		t.Errorf("Discover() with a missing source_dir = %v", err)
	}
	write(t, filepath.Join(dir, "v"+SidecarSuffix), "sources: {main: v.mov}\nsource_dir: x\n")
	if _, err := (&Loader{}).Load(Video{Name: "v", Dir: dir}); err == nil || !strings.Contains(err.Error(), "source_dir belongs in") {
		t.Errorf("Load() with source_dir in a sidecar = %v", err)
	}
}
