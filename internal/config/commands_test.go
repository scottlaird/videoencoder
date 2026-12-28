package config

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const globalCommands = `
commands:
  hyperdeck:
    argv: [lftp, -e, "mirror -c -e -R {dir}/ {path};quit;", "{host}"]
  scp:
    argv: [scp, "{files}", "{host}:{name}/"]
`

func TestCommands(t *testing.T) {
	dir := t.TempDir()
	global := filepath.Join(dir, "config.yaml")
	write(t, global, globalCommands)
	write(t, filepath.Join(dir, "v"+SidecarSuffix), `
sources: {main: v.mov}
publish:
  to: [deck1, plex]
  targets:
    deck1: {command: {name: hyperdeck, params: {host: hyperdeck1, path: /sd1/}}}
    plex: {link: "/srv/plex/{name}"}
`)
	r, err := (&Loader{GlobalPath: global}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if err := r.CheckDelivery(); err != nil {
		t.Errorf("CheckDelivery() = %v", err)
	}
	if p := r.Publish.Targets["plex"]; p.Link != "/srv/plex/v" || !p.PerVideo {
		t.Errorf("plex target = %+v", p)
	}
	deck := r.Publish.Targets["deck1"].Command
	got, err := r.Commands["hyperdeck"].Expand(deck.Params, r.Name, "/media/Hyperdeck", nil)
	want := []string{"lftp", "-e", "mirror -c -e -R /media/Hyperdeck/ /sd1/;quit;", "hyperdeck1"}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("Expand() = %q, %v; want %q", got, err, want)
	}
	got, err = r.Commands["scp"].Expand(map[string]string{"host": "plex1"}, "v", "/d", []string{"/d/a.mp4", "/d/b.mp4"})
	if want := []string{"scp", "/d/a.mp4", "/d/b.mp4", "plex1:v/"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("Expand({files}) = %q, %v; want %q", got, err, want)
	}

	// A profile keeps the commands.
	write(t, filepath.Join(dir, ProjectFile), "profiles: {p: {}}\n")
	r, err = (&Loader{GlobalPath: global}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if p, err := r.WithProfile("p"); err != nil || p.CheckDelivery() != nil {
		t.Errorf("with a profile: %v, %v", err, p.CheckDelivery())
	}

	// Without the host's command, delivery fails its check, though the
	// video still loads, as on a client.
	r, err = (&Loader{}).Load(Video{Name: "v", Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.CheckDelivery(); err == nil || !strings.Contains(err.Error(), `no command "hyperdeck"`) {
		t.Errorf("CheckDelivery() without the command = %v", err)
	}
}

func TestCommandParams(t *testing.T) {
	c := &Command{Argv: []string{"lftp", "-e", "mirror {dir}/ {path};quit;", "{host}"}}
	if got := c.Params(); !slices.Equal(got, []string{"host", "path"}) {
		t.Errorf("Params() = %q", got)
	}
	for _, tc := range []struct {
		name   string
		params map[string]string
		want   string
	}{
		{"missing", map[string]string{"host": "h"}, `"path" is required`},
		{"extra", map[string]string{"host": "h", "path": "/p", "user": "u"}, `takes no "user"`},
		{"semicolon", map[string]string{"host": "h", "path": "/p;!rm -rf ~"}, "may only have"},
		{"space", map[string]string{"host": "h", "path": "/a b"}, "may only have"},
		{"option", map[string]string{"host": "-oProxyCommand=x", "path": "/p"}, "can't start with -"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := c.Expand(tc.params, "v", "/d", nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Expand() = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestCommandErrors(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"no argv", "commands: {c: {}}", "argv is required"},
		{"program", "commands: {c: {argv: ['{prog}', x]}}", "can't be a placeholder"},
		{"files", "commands: {c: {argv: [scp, 'x{files}']}}", "argument of its own"},
		{"placeholder", "commands: {c: {argv: [echo, '{Bad}']}}", "bad placeholder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			write(t, path, tc.yaml)
			if _, err := LoadCommands(path); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("LoadCommands() = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	// Only the host's own config may define commands.
	for _, file := range []string{ProjectFile, "v" + SidecarSuffix} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "v"+SidecarSuffix), "sources: {main: v.mov}\n")
		write(t, filepath.Join(dir, file), "sources: {main: v.mov}\ncommands: {sh: {argv: [sh, -c, x]}}\n")
		if _, err := (&Loader{}).Load(Video{Name: "v", Dir: dir}); err == nil || !strings.Contains(err.Error(), "belongs in the global config") {
			t.Errorf("commands in %s: Load() = %v", file, err)
		}
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "v"+SidecarSuffix), "sources: {main: v.mov}\npublish: {targets: {x: {command: {params: {a: b}}}}}\n")
	if _, err := (&Loader{}).Load(Video{Name: "v", Dir: dir}); err == nil || !strings.Contains(err.Error(), "command.name is required") {
		t.Errorf("a command target without a name: Load() = %v", err)
	}
}

func TestCommandOnce(t *testing.T) {
	for _, tc := range []struct{ command, want string }{
		{"{name: hyperdeck, once: true, params: {host: h, path: /p/}}", ""},
		{"{name: scp, params: {host: h}}", ""},
		{"{name: scp, once: true, params: {host: h}}", "once can't be used with command scp, whose {files} differs"},
	} {
		dir := t.TempDir()
		global := filepath.Join(dir, "config.yaml")
		write(t, global, globalCommands)
		write(t, filepath.Join(dir, "v"+SidecarSuffix), "sources: {main: v.mov}\npublish: {to: [x], targets: {x: {command: "+tc.command+"}}}\n")
		r, err := (&Loader{GlobalPath: global}).Load(Video{Name: "v", Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		err = r.CheckDelivery()
		if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("CheckDelivery() of %s = %v, want %q", tc.command, err, tc.want)
		}
	}
}
