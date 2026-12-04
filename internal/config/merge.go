package config

import (
	"go.yaml.in/yaml/v4"
)

func isNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Tag == "!!null"
}

// mappingValue returns the value for key in mapping node m, or nil.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// withoutKey returns a shallow copy of mapping m without key.
func withoutKey(m *yaml.Node, key string) *yaml.Node {
	c := *m
	c.Content = nil
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value != key {
			c.Content = append(c.Content, m.Content[i], m.Content[i+1])
		}
	}
	return &c
}

// namedMaps are the mappings keyed by names the user chooses, whose
// entries a later layer can delete with null.
var namedMaps = map[string]bool{
	"sources":         true,
	"encoders":        true,
	"presets":         true,
	"renditions":      true,
	"videos":          true,
	"publish.targets": true,
	"profiles":        true,
	"pipelines":       true,
}

// mergeInto merges mapping src into mapping dst, found at path (""
// for the top level): mappings merge recursively and other values
// replace. Null deletes an entry of a named map, such as one
// rendition; anywhere else it changes nothing, so a bare "tune:" left
// in a file keeps the inherited settings rather than erasing them.
// Every value taken from src is annotated with label as a line
// comment, or with label "", keeps the comments it has. Deletions are recorded in deleted, if it's not nil, as
// "path.key", such as "encoders.h264".
func mergeInto(dst, src *yaml.Node, label, path string, deleted map[string]bool) {
	for i := 0; i+1 < len(src.Content); i += 2 {
		key, val := src.Content[i], src.Content[i+1]
		at := -1
		for j := 0; j+1 < len(dst.Content); j += 2 {
			if dst.Content[j].Value == key.Value {
				at = j
				break
			}
		}

		switch {
		case isNull(val):
			if namedMaps[path] {
				if at >= 0 {
					dst.Content = append(dst.Content[:at], dst.Content[at+2:]...)
				}
				if deleted != nil {
					deleted[path+"."+key.Value] = true
				}
			}
		case at >= 0 && val.Kind == yaml.MappingNode && dst.Content[at+1].Kind == yaml.MappingNode:
			sub := key.Value
			if path != "" {
				sub = path + "." + key.Value
			}
			mergeInto(dst.Content[at+1], val, label, sub, deleted)
		default:
			k := &yaml.Node{Kind: yaml.ScalarNode, Tag: key.Tag, Value: key.Value}
			v := copyNode(val)
			if label != "" {
				v = annotate(clean(val), label)
			}
			if at >= 0 {
				dst.Content[at], dst.Content[at+1] = k, v
			} else {
				dst.Content = append(dst.Content, k, v)
			}
		}
	}
}

// clean deep-copies n without its comments or style, so merged output
// shows only provenance.
func clean(n *yaml.Node) *yaml.Node {
	c := &yaml.Node{Kind: n.Kind, Tag: n.Tag, Value: n.Value}
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		return clean(n.Alias)
	}
	for _, child := range n.Content {
		c.Content = append(c.Content, clean(child))
	}
	return c
}

// annotate labels the leaves of n with where they came from. Scalars
// and sequences carry the label; mappings pass it to their values.
func annotate(n *yaml.Node, label string) *yaml.Node {
	switch n.Kind {
	case yaml.MappingNode:
		for i := 1; i < len(n.Content); i += 2 {
			annotate(n.Content[i], label)
		}
	case yaml.SequenceNode:
		n.Style = yaml.FlowStyle
		n.LineComment = label
	default:
		n.LineComment = label
	}
	return n
}
