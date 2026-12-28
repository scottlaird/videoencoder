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
