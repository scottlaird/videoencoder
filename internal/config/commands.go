package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Command is a delivery command: a program and its arguments, which a
// publish target runs after a render by naming it. Commands are defined
// only in the global config, the host's own, under commands:; a tree's
// config can name one and fill in its parameters, but never choose
// what runs. So whoever can write a tree can pick ffmpeg arguments for
// workers, but not a command for the master.
//
// In Argv, {name} is the video's name, {dir} its streamdir, an element
// that is exactly {files} becomes the path of each of its files, and
// any other {param} is filled in from the target's params.
type Command struct {
	Argv []string `yaml:"argv"`
}

// Commands are the delivery commands by name.
type Commands map[string]*Command

// CommandTarget is a publish target that runs a command.
type CommandTarget struct {
	// Name names an entry of the global config's commands:.
	Name string `yaml:"name"`
	// Params fill in the command's {param} placeholders. Values are
	// limited to paramValue's characters, so that one can't smuggle in
	// a shell or lftp command, or an option.
	Params map[string]string `yaml:"params"`
	// Once runs the command after the last video of a run instead of
	// after each: once for all the videos that would run it with the
	// same arguments in the same streamdir. It's for commands that
	// mirror the whole directory, so it can't take {name} or {files}.
	Once bool `yaml:"once"`
}

var (
	placeholder = regexp.MustCompile(`\{([^{}]*)\}`)
	paramName   = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	paramValue  = regexp.MustCompile(`^[A-Za-z0-9._/:@+=,][A-Za-z0-9._/:@+=,-]*$`)
)

// builtin are the placeholders every command has.
var builtin = []string{"name", "dir", "files"}

// LoadCommands reads the commands: section of the global config at
// path. A missing file, or one without commands:, gives none.
func LoadCommands(path string) (Commands, error) {
	if path == "" {
		return Commands{}, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Commands{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return Commands{}, nil
	}
	var l struct {
		Commands Commands `yaml:"commands"`
	}
	if err := yaml.Load(data, &l); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, name := range slices.Sorted(maps.Keys(l.Commands)) {
		if err := l.Commands[name].validate(); err != nil {
			return nil, fmt.Errorf("%s: commands.%s: %w", path, name, err)
		}
	}
	if l.Commands == nil {
		l.Commands = Commands{}
	}
	return l.Commands, nil
}

func (c *Command) validate() error {
	if c == nil || len(c.Argv) == 0 {
		return errors.New("argv is required")
	}
	if strings.Contains(c.Argv[0], "{") {
		return fmt.Errorf("argv[0] %q can't be a placeholder: the program is fixed here", c.Argv[0])
	}
	for _, a := range c.Argv {
		for _, m := range placeholder.FindAllStringSubmatch(a, -1) {
			if m[1] == "files" && a != "{files}" {
				return fmt.Errorf("{files} must be an argument of its own, in %q", a)
			}
			if !paramName.MatchString(m[1]) {
				return fmt.Errorf("bad placeholder %s in %q", m[0], a)
			}
		}
	}
	return nil
}

// Params lists the parameters c takes: its placeholders other than
// the built-in ones.
func (c *Command) Params() []string {
	var ps []string
	for _, a := range c.Argv {
		for _, m := range placeholder.FindAllStringSubmatch(a, -1) {
			if !slices.Contains(builtin, m[1]) && !slices.Contains(ps, m[1]) {
				ps = append(ps, m[1])
			}
		}
	}
	slices.Sort(ps)
	return ps
}

// perVideo returns the placeholder in c that differs between videos
// sharing a streamdir, or "".
func (c *Command) perVideo() string {
	for _, a := range c.Argv {
		for _, p := range []string{"{name}", "{files}"} {
			if strings.Contains(a, p) {
				return p
			}
		}
	}
	return ""
}

// Expand returns c's arguments for a video named name, whose stream or
// files are in dir, given the target's params.
func (c *Command) Expand(params map[string]string, name, dir string, files []string) ([]string, error) {
	want := c.Params()
	for _, k := range slices.Sorted(maps.Keys(params)) {
		if !slices.Contains(want, k) {
			return nil, fmt.Errorf("params: the command takes no %q (it takes %v)", k, want)
		}
		if !paramValue.MatchString(params[k]) {
			return nil, fmt.Errorf("params.%s: %q may only have letters, digits and . _ / : @ + = , -, and can't start with -", k, params[k])
		}
	}
	for _, k := range want {
		if _, ok := params[k]; !ok {
			return nil, fmt.Errorf("params: %q is required", k)
		}
	}
	values := map[string]string{"name": name, "dir": dir}
	maps.Copy(values, params)
	var argv []string
	for _, a := range c.Argv {
		if a == "{files}" {
			argv = append(argv, files...)
			continue
		}
		argv = append(argv, placeholder.ReplaceAllStringFunc(a, func(m string) string {
			return values[m[1:len(m)-1]]
		}))
	}
	return argv, nil
}

// CheckDelivery checks that each of r's publish.to targets that runs a
// command names one of this host's commands and fills in its params.
// It's checked when publishing rather than when loading, since a
// client may plan a video whose commands only the master defines.
func (r *Resolved) CheckDelivery() error {
	for _, name := range r.Publish.To {
		t := r.Publish.Targets[name]
		if t == nil || t.Command == nil {
			continue
		}
		c, ok := r.Commands[t.Command.Name]
		if !ok {
			return fmt.Errorf("publish target %q: no command %q in this host's config (have %v)", name, t.Command.Name, slices.Sorted(maps.Keys(r.Commands)))
		}
		if _, err := c.Expand(t.Command.Params, r.Name, r.Streamdir, nil); err != nil {
			return fmt.Errorf("publish target %q: command %s: %w", name, t.Command.Name, err)
		}
		if p := c.perVideo(); t.Command.Once && p != "" {
			return fmt.Errorf("publish target %q: once can't be used with command %s, whose %s differs for each video", name, t.Command.Name, p)
		}
	}
	return nil
}
