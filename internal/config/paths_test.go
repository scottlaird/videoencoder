package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPathsResolve(t *testing.T) {
	p := Paths{"webvideo": "/mnt/photo/Videos/webvideo", "nas": "/mnt/photo"}
	tests := []struct{ in, want, err string }{
		{"webvideo:2026/foo", "/mnt/photo/Videos/webvideo/2026/foo", ""},
		{"webvideo:", "/mnt/photo/Videos/webvideo", ""},
		{"nas:Videos/x.mov", "/mnt/photo/Videos/x.mov", ""},
		{"relative/a:b.mov", "relative/a:b.mov", ""},
		{"/abs/path.mov", "/abs/path.mov", ""},
		{"Foo:bar", "Foo:bar", ""}, // not a root name
		{"plex:foo", "", `no directory for logical root "plex"`},
		{"nas:../etc/passwd", "", "escapes root"},
	}
	for _, tt := range tests {
		got, err := p.Resolve(tt.in)
		if tt.err != "" {
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("Resolve(%q) = %q, %v; want an error containing %q", tt.in, got, err, tt.err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
}

func TestPathsResolveUnmappedFile(t *testing.T) {
	// A real file whose name happens to look logical is left alone.
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("notes:draft.mov", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := (Paths{}).Resolve("notes:draft.mov"); err != nil || got != "notes:draft.mov" {
		t.Errorf("Resolve() = %q, %v; want the name unchanged", got, err)
	}
}

func TestPathsLogical(t *testing.T) {
	p := Paths{"webvideo": "/mnt/photo/Videos/webvideo", "nas": "/mnt/photo"}
	tests := []struct {
		in, want string
		ok       bool
	}{
		{"/mnt/photo/Videos/webvideo/2026/foo", "webvideo:2026/foo", true}, // deepest root wins
		{"/mnt/photo/Videos/webvideo", "webvideo:", true},
		{"/mnt/photo/Videos/other", "nas:Videos/other", true},
		{"/mnt/photography/x", "", false}, // a prefix, not a parent
		{"/elsewhere", "", false},
	}
	for _, tt := range tests {
		got, ok := p.Logical(tt.in)
		if got != tt.want || ok != tt.ok {
			t.Errorf("Logical(%q) = %q, %v; want %q, %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

func TestLoadPaths(t *testing.T) {
	dir := t.TempDir()
	global := filepath.Join(dir, "config.yaml")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(global, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("paths:\n  webvideo: /mnt/v/webvideo/\n")
	p, err := LoadPaths(global)
	if err != nil || p["webvideo"] != "/mnt/v/webvideo" {
		t.Errorf("LoadPaths() = %v, %v; want webvideo cleaned to /mnt/v/webvideo", p, err)
	}
	for _, bad := range []string{"paths:\n  web: relative\n", "paths:\n  Web: /x\n"} {
		write(bad)
		if _, err := LoadPaths(global); err == nil {
			t.Errorf("LoadPaths(%q) = nil error, want one", bad)
		}
	}
	if p, err := LoadPaths(filepath.Join(dir, "missing.yaml")); err != nil || len(p) != 0 {
		t.Errorf("LoadPaths(missing) = %v, %v; want empty", p, err)
	}

	// The global config's paths: don't reach videos' configs, and a
	// project file can't set them.
	write("paths:\n  webvideo: /mnt/v/webvideo\n")
	vdir := filepath.Join(dir, "v")
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		t.Fatal(err)
	}
	l := Loader{GlobalPath: global, Overrides: map[string]any{"sources": map[string]any{"main": "foo.mov"}}}
	if _, err := l.Load(Video{Name: "foo", Dir: vdir}); err != nil {
		t.Errorf("Load() with global paths: = %v", err)
	}
	if err := os.WriteFile(filepath.Join(vdir, ProjectFile), []byte("paths:\n  x: /y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Load(Video{Name: "foo", Dir: vdir}); err == nil || !strings.Contains(err.Error(), "global config") {
		t.Errorf("Load() with paths: in a project file = %v, want an error", err)
	}
}
