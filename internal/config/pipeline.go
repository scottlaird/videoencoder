package config

import (
	"fmt"
	"maps"
	"path"
	"slices"

	"go.yaml.in/yaml/v4"
)

// Profile is an overlay on a video's config that a pipeline stage
// encodes with: faster encoders for an early stage, say, or slower ones
// for a full one. Its renditions and tune settings merge into the
// video's as another layer would. Each of its encoders replaces the
// slot's encoder entirely, rather than merging with it, since a fast
// stage's hevc_qsv shares nothing with the full stage's libx265.
//
// Renditions of a replaced encoder don't keep the qualities tuned for
// the encoder it replaced: they're tuned per profile, and written to
// the sidecar under profiles.<name>.renditions.
type Profile struct {
	Encoders   map[string]*Encoder   `yaml:"encoders"`
	Renditions map[string]*Rendition `yaml:"renditions"`
	Tune       Tune                  `yaml:"tune"`
}

// Pipeline is a sequence of stages that build a video's stream,
// fastest first, each adding renditions or replacing earlier stages'
// encodes with better ones.
type Pipeline struct {
	Stages []*Stage `yaml:"stages"`
}

// Stage is one pass of a pipeline.
type Stage struct {
	Name string `yaml:"name"`
	// Profile names the profile the stage encodes with; "" encodes with
	// the video's own config.
	Profile string `yaml:"profile"`
	// Renditions are globs over rendition names, such as "*-1080";
	// unset means every rendition.
	Renditions []string `yaml:"renditions"`
	// Tune marks the stage for "videoencoder tune", which tunes its
	// renditions under its profile.
	Tune bool `yaml:"tune"`
	// Publish publishes the stream once the stage is done; unset means
	// true.
	Publish *bool `yaml:"publish"`
	// After makes the stage wait until the named earlier stage is done.
	// Otherwise stages overlap, later ones at lower priority.
	After string `yaml:"after"`
	// Preference decides which stage's encode a slot keeps when two
	// stages build it; unset, it's the stage's position, counting from
	// 1, so later stages win.
	Preference *int `yaml:"preference"`
}

// DefaultPipeline is the pipeline a render uses unless told otherwise.
// A tree that defines none has an implied one: a single stage, named
// "default", of every rendition with the video's own config.
const DefaultPipeline = "default"

// Matches reports whether s builds the rendition named name.
func (s *Stage) Matches(name string) bool {
	if len(s.Renditions) == 0 {
		return true
	}
	return slices.ContainsFunc(s.Renditions, func(g string) bool {
		ok, _ := path.Match(g, name)
		return ok
	})
}

// Publishes reports whether the stream is published when s is done.
func (s *Stage) Publishes() bool { return s.Publish == nil || *s.Publish }

// Pref is s's preference, as Preference describes; i is its index in
// its pipeline.
func (s *Stage) Pref(i int) int {
	if s.Preference != nil {
		return *s.Preference
	}
	return i + 1
}

// Pipeline returns the pipeline named name, or the default for "".
func (c *Config) Pipeline(name string) (*Pipeline, error) {
	if name == "" {
		name = DefaultPipeline
	}
	if p, ok := c.Pipelines[name]; ok {
		return p, nil
	}
	if name == DefaultPipeline {
		return &Pipeline{Stages: []*Stage{{Name: DefaultPipeline}}}, nil
	}
	return nil, fmt.Errorf("no pipeline %q (have %v)", name, slices.Sorted(maps.Keys(c.Pipelines)))
}

// Keep values for Rendition.Keep.
const (
	KeepOne = "one"
	KeepAll = "all"
)

func (c *Config) validatePipelines() error {
	for name, p := range c.Pipelines {
		if p == nil || len(p.Stages) == 0 {
			return fmt.Errorf("pipeline %q: no stages", name)
		}
		seen := map[string]bool{}
		for i, s := range p.Stages {
			if s == nil || s.Name == "" {
				return fmt.Errorf("pipeline %q: stage %d has no name", name, i+1)
			}
			if seen[s.Name] {
				return fmt.Errorf("pipeline %q: two stages are named %q", name, s.Name)
			}
			if s.After != "" && !seen[s.After] {
				return fmt.Errorf("pipeline %q: stage %q: after: %q isn't an earlier stage", name, s.Name, s.After)
			}
			seen[s.Name] = true
			if _, ok := c.Profiles[s.Profile]; s.Profile != "" && !ok {
				return fmt.Errorf("pipeline %q: stage %q: no profile %q", name, s.Name, s.Profile)
			}
			for _, g := range s.Renditions {
				if _, err := path.Match(g, ""); err != nil {
					return fmt.Errorf("pipeline %q: stage %q: bad rendition glob %q", name, s.Name, g)
				}
			}
		}
	}
	return nil
}

// WithProfile returns r with the profile named name applied, checked
// and resolved as Load does; "" returns r itself.
func (r *Resolved) WithProfile(name string) (*Resolved, error) {
	if name == "" {
		return r, nil
	}
	p := mappingValue(mappingValue(r.raw, "profiles"), name)
	if p == nil || isNull(p) {
		return nil, fmt.Errorf("video %s: no profile %q", r.Name, name)
	}
	label := "profile " + name
	p = copyNode(p)
	merged := copyNode(r.raw)
	deleted := maps.Clone(r.deleted)
	if encs := mappingValue(p, "encoders"); encs != nil && encs.Kind == yaml.MappingNode {
		dst := child(merged, "encoders")
		renditions := mappingValue(merged, "renditions")
		for i := 0; i+1 < len(encs.Content); i += 2 {
			key, val := encs.Content[i].Value, encs.Content[i+1]
			dst.Content = deleteKey(dst.Content, key)
			if isNull(val) {
				deleted["encoders."+key] = true
				continue
			}
			relabel(val, label)
			dst.Content = append(dst.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, val)
			forgetTuned(renditions, key)
		}
		p = withoutKey(p, "encoders")
	}
	relabel(p, label)
	mergeInto(merged, p, "", "", deleted)
	out, err := finish(r.Video, merged, deleted)
	if err != nil {
		return nil, fmt.Errorf("%w (with profile %s)", err, name)
	}
	out.Profile = name
	out.Commands = r.Commands
	return out, nil
}

// forgetTuned removes, from the renditions of encoder enc, the
// qualities set or tuned for the encoder a profile replaced, so they
// take the new encoder's or the profile's own.
func forgetTuned(renditions *yaml.Node, enc string) {
	if renditions == nil || renditions.Kind != yaml.MappingNode {
		return
	}
	for i := 1; i < len(renditions.Content); i += 2 {
		r := renditions.Content[i]
		if e := mappingValue(r, "encoder"); e == nil || e.Value != enc {
			continue
		}
		r.Content = deleteKey(deleteKey(r.Content, "quality"), "tuned_for")
		if h := mappingValue(r, "hdr"); h != nil && h.Kind == yaml.MappingNode {
			h.Content = deleteKey(h.Content, "quality")
		}
	}
}

// deleteKey removes key from a mapping's content.
func deleteKey(content []*yaml.Node, key string) []*yaml.Node {
	for i := 0; i+1 < len(content); i += 2 {
		if content[i].Value == key {
			return append(content[:i:i], content[i+2:]...)
		}
	}
	return content
}
