package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"
)

// MainSource is the label a source_dir gives a file with no suffix. One
// with suffixes is labeled with them, such as "hdr" or "hdr-8k".
const MainSource = "main"

// DefaultSourceSuffixes are the endings that mark a file in a source_dir
// as a version of another, as name-hdr.mov and name-8k.mov are of
// name.mov.
var DefaultSourceSuffixes = []string{"sdr", "hdr", "1080p", "4k", "6k", "8k"}

// sourceExts are the files in a source_dir that are videos.
var sourceExts = []string{".m4v", ".mkv", ".mov", ".mp4", ".mxf"}

const (
	// settleTime is how long a file in a source_dir must go unmodified
	// before Discover takes it to be finished.
	settleTime = 2 * time.Minute
	// maxExport is longer than any export takes.
	maxExport = 24 * time.Hour
)

// growthWait is how long Discover watches recent files for growth.
var growthWait = 5 * time.Second

// scanned is one video found in a source_dir.
type scanned struct {
	sources map[string]string // label → path
	// conflict says why the sources can't be used, if two files claim
	// one label.
	conflict error
}

// scanSources groups the video files directly in dir into videos by
// name. name.mov, name-hdr.mov and name-hdr-8k.mov, with any case of
// suffix and extension, are sources of the video "name". It only lists
// dir, without looking at each file, since every video's config load
// calls it and dir may be large and on a network share.
func scanSources(dir string, suffixes []string) (map[string]*scanned, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("source_dir: %w", err)
	}
	videos := map[string]*scanned{}
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if strings.HasPrefix(e.Name(), ".") || !slices.Contains(sourceExts, strings.ToLower(ext)) {
			continue
		}
		if e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		name, label := splitSourceName(strings.TrimSuffix(e.Name(), ext), suffixes)
		v := videos[name]
		if v == nil {
			v = &scanned{sources: map[string]string{}}
			videos[name] = v
		}
		if other, ok := v.sources[label]; ok {
			v.conflict = fmt.Errorf("%s and %s are both its %q source; rename or remove one", filepath.Base(other), e.Name(), label)
			continue
		}
		v.sources[label] = path
	}
	return videos, nil
}

// splitSourceName splits a file name, without its extension, into its
// video's name and the label of the source it is: the suffixes on its
// end, in any order there but in the order of suffixes in the label,
// so "hike-8k-hdr" is hike's "hdr-8k".
func splitSourceName(stem string, suffixes []string) (name, label string) {
	name = stem
	found := map[string]bool{}
	for {
		i := strings.LastIndex(name, "-")
		if i <= 0 {
			break
		}
		suffix := strings.ToLower(name[i+1:])
		if !slices.Contains(suffixes, suffix) || found[suffix] {
			break
		}
		found[suffix] = true
		name = name[:i]
	}
	var labels []string
	for _, s := range suffixes {
		if found[s] {
			labels = append(labels, s)
		}
	}
	if len(labels) == 0 {
		return stem, MainSource
	}
	return name, strings.Join(labels, "-")
}

// sourceSuffixes is the source_suffixes of the project file at path, in
// lower case, or DefaultSourceSuffixes if it has none.
func sourceSuffixes(project *yaml.Node, path string) ([]string, error) {
	n := mappingValue(project, "source_suffixes")
	if n == nil || isNull(n) {
		return DefaultSourceSuffixes, nil
	}
	var list []string
	if err := n.Load(&list); err != nil {
		return nil, fmt.Errorf("%s: source_suffixes: %w", path, err)
	}
	for i, s := range list {
		if s == "" || strings.Contains(s, "-") {
			return nil, fmt.Errorf("%s: source_suffixes: %q must be a word, without its dash", path, s)
		}
		list[i] = strings.ToLower(s)
	}
	return list, nil
}

// settling returns the names of the videos with a source that is being
// written. A file changed within settleTime of now counts, but over SMB
// a file can keep its first modification time until it's closed, so
// ones changed within maxExport are also watched for growth. A time
// well in the future is a wrong clock, not a recent change.
func settling(videos map[string]*scanned, now time.Time) (map[string]bool, error) {
	busy := map[string]bool{}
	sizes := map[string]int64{} // of the files to watch
	for name, v := range videos {
		for _, path := range v.sources {
			st, err := os.Stat(path)
			if err != nil {
				return nil, fmt.Errorf("source_dir: %w", err)
			}
			switch age := now.Sub(st.ModTime()).Abs(); {
			case age < settleTime:
				busy[name] = true
			case age < maxExport:
				sizes[path] = st.Size()
			}
		}
	}
	if len(sizes) == 0 {
		return busy, nil
	}
	time.Sleep(growthWait)
	for name, v := range videos {
		for _, path := range v.sources {
			size, watched := sizes[path]
			if !watched {
				continue
			}
			st, err := os.Stat(path)
			if err != nil {
				return nil, fmt.Errorf("source_dir: %w", err)
			}
			if st.Size() != size {
				busy[name] = true
			}
		}
	}
	return busy, nil
}
