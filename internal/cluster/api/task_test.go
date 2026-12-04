package api

import (
	"slices"
	"testing"

	"github.com/scottlaird/videoencoder/internal/config"
)

func TestTokenize(t *testing.T) {
	paths := config.Paths{"webvideo": "/space/web", "photo": "/space/photo", "nested": "/space/photo/Videos"}
	for _, tt := range []struct{ in, want string }{
		{"/space/web/2026/foo.mov", "{{root:webvideo}}/2026/foo.mov"},
		{"/space/web", "{{root:webvideo}}"},
		{"/space/photo/Videos/x.mov", "{{root:nested}}/x.mov"},
		{"/space/photo/x.mov", "{{root:photo}}/x.mov"},
		{"/space/photography/x.mov", "/space/photography/x.mov"},
		{"/old/space/web/x", "/old/space/web/x"},
		{"movie='/space/web/logo.png':loop=0,scale=640:-1", "movie='{{root:webvideo}}/logo.png':loop=0,scale=640:-1"},
		{"-c:v", "-c:v"},
	} {
		got := Tokenize(paths, tt.in)
		if got != tt.want {
			t.Errorf("Tokenize(%q) = %q, want %q", tt.in, got, tt.want)
		}
		back, err := Detokenize(paths, got)
		if err != nil || back != tt.in {
			t.Errorf("Detokenize(%q) = %q, %v; want %q", got, back, err, tt.in)
		}
	}
	// Another host mounts the same roots elsewhere.
	there := config.Paths{"webvideo": "/mnt/web/"}
	if got, err := Detokenize(there, "{{root:webvideo}}/a.mov"); err != nil || got != "/mnt/web/a.mov" {
		t.Errorf("Detokenize elsewhere = %q, %v", got, err)
	}
	if _, err := Detokenize(there, "{{root:photo}}/a.mov"); err == nil {
		t.Error("Detokenize with an unmapped root = nil error")
	}
}

func TestTaskRoots(t *testing.T) {
	task := Task{Args: []string{"-i", "{{root:b}}/x", "{{root:a}}/y.partial-{{attempt}}.mp4"}, Inputs: []Input{{Path: "{{root:b}}/x"}}}
	if got := task.Roots(); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("Roots() = %v", got)
	}
}
