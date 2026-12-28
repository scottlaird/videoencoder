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
		{"canyon1-hdr-8k", "canyon1", "hdr-8k"},
		{"canyon1-8K-HDR", "canyon1", "hdr-8k"},
		{"marsh-8k", "marsh", "8k"},
		{"snow-fast-8k", "snow-fast", "8k"},
		{"snow-hdr-fast", "snow-hdr-fast", "main"},
		{"snow-hdr-hdr", "snow-hdr", "hdr"},
		{"canyonhdr", "canyonhdr", "main"},
		{"-hdr", "-hdr", "main"},
	} {
		if name, label := splitSourceName(tc.stem, DefaultSourceSuffixes); name != tc.name || label != tc.label {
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
	defer func(d time.Duration) { growthWait = d }(growthWait)
	growthWait = 200 * time.Millisecond
	now, dir := time.Now(), t.TempDir()
	videos := map[string]*scanned{}
	add := func(name string, age time.Duration) string {
		p := filepath.Join(dir, name+".mov")
		write(t, p, "")
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		videos[name] = &scanned{sources: map[string]string{MainSource: p}}
		return p
	}
	add("now", 0)
	add("minute", time.Minute)
	add("clockskew", -10*time.Second)
	add("hour", time.Hour)
	add("future", -48*time.Hour)
	growing := add("growing", time.Hour)
	// Like an export over SMB, it grows but keeps its time.
	time.AfterFunc(growthWait/4, func() {
		os.WriteFile(growing, []byte("more"), 0o644)
		os.Chtimes(growing, now.Add(-time.Hour), now.Add(-time.Hour))
	})
	got, err := settling(videos, now)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"now": true, "minute": true, "clockskew": true, "growing": true}
	if !maps.Equal(got, want) {
		t.Errorf("settling() = %v, want %v", got, want)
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

func TestSourceSuffixes(t *testing.T) {
	root := t.TempDir()
	writeSources(t, filepath.Join(root, "src"), "a.mov", "a-hdr-8k.mov", "a-Proxy.mov")
	for _, tc := range []struct {
		setting string
		want    []string
	}{
		{"", []string{"a", "a-Proxy"}},
		{"source_suffixes: [hdr, 8K, proxy]\n", []string{"a"}},
		{"source_suffixes: []\n", []string{"a", "a-Proxy", "a-hdr-8k"}},
	} {
		enc := filepath.Join(root, "enc")
		write(t, filepath.Join(enc, ProjectFile), "source_dir: ../src\n"+tc.setting)
		videos, err := Discover(enc)
		if err != nil {
			t.Fatal(err)
		}
		if got := names(videos); !slices.Equal(got, tc.want) {
			t.Errorf("with %q, Discover() = %v, want %v", tc.setting, got, tc.want)
		}
		if len(tc.want) != 1 {
			continue
		}
		r, err := (&Loader{}).Load(videos[0])
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.SourceLabels(), []string{"hdr-8k", "main", "proxy"}; !slices.Equal(got, want) {
			t.Errorf("sources = %v, want %v", got, want)
		}
	}
}
