package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Paths maps logical roots to this host's directories, from the global
// config's paths: section. A logical path is "root:relative/path", such
// as "webvideo:2026/20261101-foo", and names the same file on every
// host that mounts root, wherever it is mounted.
type Paths map[string]string

// rootName is what a logical root may be called. It can't contain a
// path separator, so "a/b:c" is never a logical path.
var rootName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// LoadPaths reads the paths: section of the global config at path. A
// missing file, or one without paths:, gives no roots.
func LoadPaths(path string) (Paths, error) {
	if path == "" {
		return Paths{}, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Paths{}, nil
	}
	if err != nil {
		return nil, err
	}
	var l struct {
		Paths Paths `yaml:"paths"`
	}
	if err := yaml.Load(data, &l); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if l.Paths == nil {
		l.Paths = Paths{}
	}
	if err := l.Paths.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for name, dir := range l.Paths {
		l.Paths[name] = filepath.Clean(dir)
	}
	return l.Paths, nil
}

// Validate checks that every root has a usable name and an absolute
// directory.
func (p Paths) Validate() error {
	for _, name := range slices.Sorted(maps.Keys(p)) {
		if !rootName.MatchString(name) {
			return fmt.Errorf("paths: %q isn't a valid root name (lowercase letters, digits, - and _, starting with a letter)", name)
		}
		if !filepath.IsAbs(p[name]) {
			return fmt.Errorf("paths.%s: %q must be an absolute directory", name, p[name])
		}
	}
	return nil
}

// Split reports whether s has the form of a logical path, and if so
// returns its root and the slash-separated path within it.
func Split(s string) (root, rel string, ok bool) {
	root, rel, found := strings.Cut(s, ":")
	if !found || !rootName.MatchString(root) {
		return "", "", false
	}
	return root, rel, true
}

// Resolve maps s to a path on this host if it is a logical path, and
// returns any other path unchanged. A logical path whose root this
// host doesn't map is an error, unless a file of that name exists
// here: "notes:draft.mov" is then just an odd file name.
func (p Paths) Resolve(s string) (string, error) {
	root, rel, ok := Split(s)
	if !ok {
		return s, nil
	}
	dir, mapped := p[root]
	if !mapped {
		if _, err := os.Stat(s); err == nil {
			return s, nil
		}
		return "", fmt.Errorf("%s: no directory for logical root %q in paths: (known roots: %s)", s, root, p.names())
	}
	clean := filepath.Clean(filepath.Join(dir, filepath.FromSlash(rel)))
	if !within(dir, clean) {
		return "", fmt.Errorf("%s: escapes root %q", s, root)
	}
	return clean, nil
}

// Logical returns the logical path for abs, under the deepest root that
// contains it, or false if no root does. Roots may nest; the deepest
// wins so that a tree mounted inside another is named by its own root.
func (p Paths) Logical(abs string) (string, bool) {
	abs = filepath.Clean(abs)
	best, bestDir := "", ""
	for name, dir := range p {
		if within(dir, abs) && len(dir) > len(bestDir) {
			best, bestDir = name, dir
		}
	}
	if best == "" {
		return "", false
	}
	rel, err := filepath.Rel(bestDir, abs)
	if err != nil {
		return "", false
	}
	if rel == "." {
		rel = ""
	}
	return best + ":" + filepath.ToSlash(rel), true
}

func (p Paths) names() string {
	if len(p) == 0 {
		return "none"
	}
	return strings.Join(slices.Sorted(maps.Keys(p)), ", ")
}

// within reports whether path is dir or inside it. Both must be clean.
func within(dir, path string) bool {
	if path == dir {
		return true
	}
	if dir == string(filepath.Separator) {
		return strings.HasPrefix(path, dir)
	}
	return strings.HasPrefix(path, dir+string(filepath.Separator))
}
