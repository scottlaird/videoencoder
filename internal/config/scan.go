package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Source labels that a source_dir gives its files.
const (
	MainSource = "main" // name.mov
	SDRSource  = "sdr"  // name-sdr.mov
	HDRSource  = "hdr"  // name-hdr.mov
)

// sourceExts are the files in a source_dir that are videos.
var sourceExts = []string{".m4v", ".mkv", ".mov", ".mp4", ".mxf"}

// settleTime is how long a file in a source_dir must go unmodified
// before Discover takes it to be finished: an export in progress keeps
// changing its file.
const settleTime = 2 * time.Minute

// scanned is one video found in a source_dir.
type scanned struct {
	sources map[string]string // label → path
	// conflict says why the sources can't be used, if two files claim
	// one label.
	conflict error
}

// scanSources groups the video files directly in dir into videos by
// name. name.mov, name-sdr.mov and name-hdr.mov, with any case of
// suffix and extension, are sources of the video "name". It only lists
// dir, without looking at each file, since every video's config load
// calls it and dir may be large and on a network share.
func scanSources(dir string) (map[string]*scanned, error) {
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
		name, label := splitSourceName(strings.TrimSuffix(e.Name(), ext))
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
// video's name and the label of the source it is.
func splitSourceName(stem string) (name, label string) {
	lower := strings.ToLower(stem)
	for _, label := range []string{SDRSource, HDRSource} {
		if n := len(stem) - len(label) - 1; n > 0 && strings.HasSuffix(lower, "-"+label) {
			return stem[:n], label
		}
	}
	return stem, MainSource
}

// settling reports whether any of v's sources may still be being
// written at now. A time well in the future is a wrong clock, not a
// recent change.
func (v *scanned) settling(now time.Time) (bool, error) {
	for _, path := range v.sources {
		st, err := os.Stat(path)
		if err != nil {
			return false, fmt.Errorf("source_dir: %w", err)
		}
		if now.Sub(st.ModTime()).Abs() < settleTime {
			return true, nil
		}
	}
	return false, nil
}
