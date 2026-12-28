package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

const (
	// ProjectFile is the per-directory config file name.
	ProjectFile = "videoencoder.yaml"
	// SidecarSuffix ends a per-video config file name: "foo.video.yaml"
	// configures the video named "foo".
	SidecarSuffix = ".video.yaml"
)

// Video identifies one video to encode: a name in a directory.
type Video struct {
	Name string
	// Dir is the absolute directory the video lives in. Relative paths
	// in its config are relative to it.
	Dir string
}

// Loader merges the config layers for videos.
type Loader struct {
	// GlobalPath is the user's config file; a missing file is fine.
	GlobalPath string
	// Overrides is the highest-priority layer, from the command line.
	Overrides map[string]any
}

// DefaultGlobalPath is $XDG_CONFIG_HOME/videoencoder/config.yaml, or
// ~/.config/videoencoder/config.yaml.
func DefaultGlobalPath() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "videoencoder", "config.yaml")
}

// Resolved is a video's merged config, with paths made absolute and
// {name} expanded.
type Resolved struct {
	Video
	Config
	// Merged is the merged YAML with each value annotated with the file
	// it came from, for display.
	Merged *yaml.Node
	// Profile is the profile applied, by WithProfile, or "".
	Profile string
	// Commands are the delivery commands of the global config, which
	// publish targets name.
	Commands Commands

	// raw is the merged layers before presets are expanded, and deleted
	// the entries they deleted, for WithProfile.
	raw     *yaml.Node
	deleted map[string]bool
}

// source is one config layer.
type source struct {
	label string // shown in provenance comments
	node  *yaml.Node
}

// Load merges every layer that applies to v.
func (l *Loader) Load(v Video) (*Resolved, error) {
	layers, err := l.layers(v)
	if err != nil {
		return nil, err
	}

	merged := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	deleted := map[string]bool{}
	for _, s := range layers {
		mergeInto(merged, s.node, s.label, "", deleted)
	}
	r, err := finish(v, merged, deleted)
	if err != nil {
		return nil, err
	}
	if r.Commands, err = LoadCommands(l.GlobalPath); err != nil {
		return nil, err
	}
	return r, nil
}

// finish expands, decodes, checks and resolves merged layers.
func finish(v Video, merged *yaml.Node, deleted map[string]bool) (*Resolved, error) {
	raw := copyNode(merged)
	if err := expandEncoders(merged, deleted); err != nil {
		return nil, fmt.Errorf("video %s in %s: %w", v.Name, v.Dir, err)
	}

	r := &Resolved{Video: v, Merged: merged, raw: raw, deleted: deleted}
	if err := merged.Load(&r.Config, yaml.WithKnownFields()); err != nil {
		return nil, fmt.Errorf("video %s: %w", v.Name, err)
	}
	// The presets are folded into the encoders that use them, so
	// showing them again would only be noise.
	r.Merged = withoutKey(merged, "presets")
	if err := r.checkLibrary(); err != nil {
		return nil, fmt.Errorf("video %s in %s: %w", v.Name, v.Dir, err)
	}
	r.Metadata.fillFrom(v.Name)
	r.resolvePaths()
	if err := r.Validate(); err != nil {
		return nil, fmt.Errorf("video %s in %s: %w", v.Name, v.Dir, err)
	}
	if err := r.resolveQualities(); err != nil {
		return nil, fmt.Errorf("video %s in %s: %w", v.Name, v.Dir, err)
	}
	return r, nil
}

// resolveQualities sets the quality of each rendition with
// quality_from, following chains, and shows the result in Merged.
func (r *Resolved) resolveQualities() error {
	done := map[string]bool{}
	var resolve func(name string, path []string) error
	resolve = func(name string, path []string) error {
		rd := r.Renditions[name]
		if done[name] || rd.QualityFrom == "" {
			return nil
		}
		path = append(path, name)
		if slices.Contains(path[:len(path)-1], name) {
			return fmt.Errorf("rendition %q: quality_from loops: %s", name, strings.Join(path, " -> "))
		}
		from, ok := r.Renditions[rd.QualityFrom]
		if !ok {
			return fmt.Errorf("rendition %q: quality_from: no rendition %q", name, rd.QualityFrom)
		}
		if from.Encoder != rd.Encoder {
			return fmt.Errorf("rendition %q: quality_from %q uses encoder %q, not %q", name, rd.QualityFrom, from.Encoder, rd.Encoder)
		}
		if err := resolve(rd.QualityFrom, path); err != nil {
			return err
		}
		rd.Quality = from.Quality + rd.QualityOffset
		done[name] = true
		m := child(child(r.Merged, "renditions"), name)
		setScalar(m, "quality", formatQuality(rd.Quality), "!!float").LineComment = rd.Follows()
		// The HDR quality follows too, so a rendition that follows
		// one with HDR settings keeps the same offset in both tones.
		if rd.HDR != nil {
			rd.HDR.Quality = nil
		}
		if from.HDR != nil && from.HDR.Quality != nil {
			if rd.HDR == nil {
				rd.HDR = &RenditionHDR{}
			}
			q := *from.HDR.Quality + rd.QualityOffset
			rd.HDR.Quality = &q
			setScalar(child(m, "hdr"), "quality", formatQuality(q), "!!float").LineComment = rd.Follows()
		}
		return nil
	}
	for _, name := range r.RenditionNames() {
		if err := resolve(name, nil); err != nil {
			return err
		}
	}
	return nil
}

func (l *Loader) layers(v Video) ([]source, error) {
	def, err := parseLayer(defaultYAML, "default")
	if err != nil {
		return nil, fmt.Errorf("built-in defaults: %w", err)
	}
	layers := []source{{"default", def}}

	if l.GlobalPath != "" {
		n, err := loadLayerFile(l.GlobalPath)
		if err != nil {
			return nil, err
		}
		if n != nil {
			layers = append(layers, source{l.GlobalPath, withoutKeys(n, "videos", "source_dir", "source_suffixes", "paths", "commands")})
		}
	}

	var entry *yaml.Node
	for _, dir := range ancestors(v.Dir) {
		path := filepath.Join(dir, ProjectFile)
		n, err := loadLayerFile(path)
		if err != nil {
			return nil, err
		}
		if n == nil {
			continue
		}
		if mappingValue(n, "paths") != nil {
			return nil, fmt.Errorf("%s: paths: belongs in the global config, since it says where this host mounts each root", path)
		}
		if mappingValue(n, "commands") != nil {
			return nil, fmt.Errorf("%s: %s", path, commandsGlobalOnly)
		}
		layers = append(layers, source{path, withoutKeys(n, "videos", "source_dir", "source_suffixes")})
		if dir == v.Dir {
			if s, err := scannedLayer(n, v, path); err != nil {
				return nil, err
			} else if s != nil {
				layers = append(layers, source{path + " source_dir", s})
			}
			if src := sourceDir(n, path); src != "" {
				m, err := metadataLayer(src, v.Name)
				if err != nil {
					return nil, err
				}
				if m != nil {
					layers = append(layers, source{filepath.Join(src, MetadataFile), m})
				}
			}
			if entry, err = videoEntry(n, v.Name, path); err != nil {
				return nil, err
			}
		}
	}
	if entry != nil {
		layers = append(layers, source{filepath.Join(v.Dir, ProjectFile) + " videos." + v.Name, entry})
	}

	sidecar := filepath.Join(v.Dir, v.Name+SidecarSuffix)
	n, err := loadLayerFile(sidecar)
	if err != nil {
		return nil, err
	}
	if n != nil {
		if mappingValue(n, "videos") != nil {
			return nil, fmt.Errorf("%s: a sidecar can't define videos", sidecar)
		}
		for _, k := range []string{"source_dir", "source_suffixes"} {
			if mappingValue(n, k) != nil {
				return nil, fmt.Errorf("%s: %s belongs in a %s, since it defines many videos", sidecar, k, ProjectFile)
			}
		}
		if mappingValue(n, "paths") != nil {
			return nil, fmt.Errorf("%s: paths: belongs in the global config, since it says where this host mounts each root", sidecar)
		}
		if mappingValue(n, "commands") != nil {
			return nil, fmt.Errorf("%s: %s", sidecar, commandsGlobalOnly)
		}
		layers = append(layers, source{sidecar, n})
	}

	if len(l.Overrides) > 0 {
		var o yaml.Node
		if err := o.Encode(l.Overrides); err != nil {
			return nil, fmt.Errorf("command-line overrides: %w", err)
		}
		layers = append(layers, source{"command line", &o})
	}
	return layers, nil
}

// withoutKeys is withoutKey for several keys.
func withoutKeys(n *yaml.Node, keys ...string) *yaml.Node {
	for _, k := range keys {
		n = withoutKey(n, k)
	}
	return n
}

// sourceDir is the source_dir of the project file at path, as an
// absolute path, or "" if it has none.
func sourceDir(project *yaml.Node, path string) string {
	n := mappingValue(project, "source_dir")
	if n == nil || n.Value == "" || isNull(n) {
		return ""
	}
	if filepath.IsAbs(n.Value) {
		return filepath.Clean(n.Value)
	}
	return filepath.Join(filepath.Dir(path), n.Value)
}

// scannedLayer returns the sources that the source_dir of the project
// file at path has for v, or nil.
func scannedLayer(project *yaml.Node, v Video, path string) (*yaml.Node, error) {
	dir := sourceDir(project, path)
	if dir == "" {
		return nil, nil
	}
	suffixes, err := sourceSuffixes(project, path)
	if err != nil {
		return nil, err
	}
	videos, err := scanSources(dir, suffixes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s := videos[v.Name]
	if s == nil {
		return nil, nil
	}
	if s.conflict != nil {
		return nil, fmt.Errorf("video %s in %s: %w", v.Name, dir, s.conflict)
	}
	var n yaml.Node
	if err := n.Encode(map[string]any{"sources": s.sources}); err != nil {
		return nil, err
	}
	return &n, nil
}

// videoEntry returns the "videos.<name>" layer of a project file, or nil.
func videoEntry(project *yaml.Node, name, path string) (*yaml.Node, error) {
	videos := mappingValue(project, "videos")
	if videos == nil {
		return nil, nil
	}
	e := mappingValue(videos, name)
	if e == nil || isNull(e) {
		return nil, nil
	}
	if e.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: videos.%s must be a mapping", path, name)
	}
	var c Config
	if err := e.Load(&c, yaml.WithKnownFields()); err != nil {
		return nil, fmt.Errorf("%s: videos.%s: %w", path, name, err)
	}
	return e, nil
}

// loadMapping parses a YAML file whose top level is a mapping. A
// missing or empty file is (nil, nil).
func loadMapping(path string) (*yaml.Node, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseMapping(data, path)
}

// loadLayerFile parses and checks one config file. A missing or empty
// file is (nil, nil).
func loadLayerFile(path string) (*yaml.Node, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseLayer(data, path)
}

// parseLayer parses data as a config layer, rejecting unknown keys.
func parseLayer(data []byte, label string) (*yaml.Node, error) {
	n, err := parseMapping(data, label)
	if err != nil || n == nil {
		return nil, err
	}
	var l layer
	if err := n.Load(&l, yaml.WithKnownFields()); err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	return n, nil
}

// parseMapping parses data as a YAML mapping, or nil if it's empty.
func parseMapping(data []byte, label string) (*yaml.Node, error) {
	var doc yaml.Node
	l, err := yaml.NewLoader(bytes.NewReader(data))
	if err == nil {
		err = l.Load(&doc)
	}
	if errors.Is(err, io.EOF) { // no document at all, or only comments
		return nil, nil
	}
	if err == nil {
		var more yaml.Node
		if e := l.Load(&more); e == nil {
			err = errors.New("has more than one YAML document")
		} else if !errors.Is(e, io.EOF) {
			err = e
		}
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	if doc.Kind == 0 || len(doc.Content) == 0 || isNull(doc.Content[0]) {
		return nil, nil
	}
	n := doc.Content[0]
	if n.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: top level must be a mapping", label)
	}
	return n, nil
}

// ancestors returns dir and its parents, root first.
func ancestors(dir string) []string {
	var dirs []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		dirs = append(dirs, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	slices.Reverse(dirs)
	return dirs
}

func (r *Resolved) resolvePaths() {
	abs := func(p string) string {
		p = strings.ReplaceAll(p, "{name}", r.Name)
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(r.Dir, p)
	}
	r.Outdir = abs(r.Outdir)
	r.Streamdir = abs(r.Streamdir)
	if r.Tune.VMAFModel != BuiltinVMAFModel {
		r.Tune.VMAFModel = abs(r.Tune.VMAFModel)
	}
	if r.Tune.VMAFModel2160 != BuiltinVMAFModel {
		r.Tune.VMAFModel2160 = abs(r.Tune.VMAFModel2160)
	}
	if h := &r.Tune.HDR; h.VMAFModel != BuiltinVMAFModel {
		h.VMAFModel = abs(h.VMAFModel)
	}
	if h := &r.Tune.HDR; h.VMAFModel2160 != BuiltinVMAFModel {
		h.VMAFModel2160 = abs(h.VMAFModel2160)
	}
	for label, src := range r.Sources {
		r.Sources[label] = abs(src)
	}
	for _, rd := range r.Renditions {
		if rd == nil {
			continue
		}
		if rd.File == "" && r.Output == OutputFiles {
			rd.File = DefaultFile
		}
		nameYear := r.Name
		if y := r.Metadata.Year(); y != "" {
			nameYear += " (" + y + ")"
		}
		rd.File = strings.NewReplacer("{name}", r.Name, "{name_year}", nameYear).Replace(rd.File)
	}
	for _, t := range r.Publish.Targets {
		if t == nil {
			continue
		}
		if t.Dir != "" {
			t.PerVideo = strings.Contains(t.Dir, "{name}")
			t.Dir = abs(t.Dir)
		}
		if t.Link != "" {
			t.PerVideo = strings.Contains(t.Link, "{name}")
			t.Link = abs(t.Link)
		}
		if t.S3 != nil {
			t.PerVideo = strings.Contains(t.S3.Prefix, "{name}")
			t.S3.Prefix = strings.ReplaceAll(t.S3.Prefix, "{name}", r.Name)
			if t.S3.Prefix != "" && !strings.HasSuffix(t.S3.Prefix, "/") {
				t.S3.Prefix += "/"
			}
		}
	}
}

// commandsGlobalOnly explains why a tree can't define commands.
const commandsGlobalOnly = "commands: belongs in the global config: a tree's config can name a delivery command, but only the host's own config can say what it runs"
