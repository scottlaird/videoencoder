package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/conf"
)

// pathsConfig writes a global config mapping root "media" to a new
// directory, and returns both.
func pathsConfig(t *testing.T) (global, media string) {
	t.Helper()
	dir := t.TempDir()
	media = filepath.Join(dir, "media")
	os.MkdirAll(filepath.Join(media, "2026"), 0o755)
	global = filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(global, []byte("paths:\n  media: "+media+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return global, media
}

func TestGoalRequest(t *testing.T) {
	global, media := pathsConfig(t)
	o := options{mode: "render", publish: true, rebuild: "av1-*", pipeline: "web", globalPath: global,
		overrides: map[string]any{"publish": map[string]any{"to": []string{"s3"}}, "tune": map[string]any{"jobs": 2}},
		paths:     []string{filepath.Join(media, "2026", "foo.mov"), "media:2026/bar"}}
	req, err := goalRequest(o)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(req.Targets, " "); got != "media:2026/foo.mov media:2026/bar" {
		t.Errorf("targets = %s", got)
	}
	if req.Rebuild != "av1-*" || req.NoPublish || req.Overrides["publish"] == nil || req.Overrides["tune"] != nil {
		t.Errorf("request = %+v", req)
	}
	// Round trip: the master's options match the local ones.
	back := goalOptions(req, global)
	if back.rebuild != o.rebuild || back.pipeline != "web" || !back.publish || back.paths[1] != "media:2026/bar" {
		t.Errorf("goalOptions() = %+v", back)
	}
	if back.mode != "render" {
		t.Errorf("goalOptions() mode = %q, want render", back.mode)
	}
	// A tune goal tunes.
	o.mode = "tune"
	if req, err = goalRequest(o); err != nil || !req.Tune {
		t.Errorf("tune: request = %+v, %v", req, err)
	}
	if back := goalOptions(req, global); back.mode != "tune" {
		t.Errorf("tune: goalOptions() mode = %q", back.mode)
	}

	for _, tt := range []struct {
		o    options
		want string
	}{
		{options{globalPath: global, paths: []string{"/nowhere/foo.mov"}, overrides: map[string]any{}}, "isn't under any logical root"},
		{options{globalPath: global, paths: []string{"media:x"}, overrides: map[string]any{"outdir": "/tmp/x"}}, "--outdir isn't supported"},
	} {
		if _, err := goalRequest(tt.o); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("goalRequest(%v) = %v, want %q", tt.o.paths, err, tt.want)
		}
	}
}

func TestGoalCheck(t *testing.T) {
	global, media := pathsConfig(t)
	check := goalCheck(global)
	if err := check(api.GoalRequest{Targets: []string{filepath.Join(media, "x")}}); err == nil || !strings.Contains(err.Error(), "logical paths") {
		t.Errorf("an absolute target = %v", err)
	}
	if err := check(api.GoalRequest{Targets: []string{"photos:x"}}); err == nil || !strings.Contains(err.Error(), "photos") {
		t.Errorf("an unmapped root = %v", err)
	}
	if err := check(api.GoalRequest{Targets: []string{"media:2026/missing.mov"}}); err == nil {
		t.Error("a missing file = nil error")
	}
	if err := check(api.GoalRequest{Targets: []string{"media:2026"}}); err == nil || !strings.Contains(err.Error(), "no videos") {
		t.Errorf("an empty directory = %v", err)
	}
	os.WriteFile(filepath.Join(media, "2026", "foo.mov"), []byte("x"), 0o644)
	if err := check(api.GoalRequest{Targets: []string{"media:2026/foo.mov"}}); err != nil {
		t.Errorf("a media file = %v", err)
	}
	if err := check(api.GoalRequest{Targets: []string{"media:2026/foo.mov"}, Pipeline: "web"}); err == nil || !strings.Contains(err.Error(), `no pipeline "web"`) {
		t.Errorf("an unknown pipeline = %v", err)
	}
}

func TestGoalDir(t *testing.T) {
	_, media := pathsConfig(t)
	t.Setenv("XDG_STATE_HOME", "/state")
	if got, _ := goalDir(confMaster(""), nil); got != "/state/videoencoder/goals" {
		t.Errorf("default = %s", got)
	}
	paths := map[string]string{"state": media}
	if got, _ := goalDir(confMaster(""), paths); got != filepath.Join(media, "goals") {
		t.Errorf("with a state root = %s", got)
	}
	if got, _ := goalDir(confMaster("state:elsewhere"), paths); got != filepath.Join(media, "elsewhere") {
		t.Errorf("with state: = %s", got)
	}
}

func confMaster(state string) conf.Master { return conf.Master{State: state} }
