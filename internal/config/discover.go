package config

import (
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Discover finds every video defined under root: by a
// "<name>.video.yaml" sidecar, by an entry under "videos:" in a
// videoencoder.yaml, or by files in that videoencoder.yaml's
// source_dir. A video defined several ways is returned once. One whose
// files are ambiguous, or changed so recently that they may still be
// being written, is left out with a warning. Hidden
// files and directories are skipped, among them the "._" AppleDouble
// files macOS writes on network and FAT volumes. If root is a sidecar
// file, it returns just that video.
func Discover(root string) ([]Video, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		name, ok := strings.CutSuffix(filepath.Base(root), SidecarSuffix)
		if !ok {
			return nil, fmt.Errorf("%s is not a %s file or a directory", root, SidecarSuffix)
		}
		return []Video{{Name: name, Dir: filepath.Dir(root)}}, nil
	}

	seen := map[Video]bool{}
	skip := map[Video]bool{} // by source_dir, whatever else defines them
	var videos []Video
	add := func(v Video) {
		if !seen[v] {
			seen[v] = true
			videos = append(videos, v)
		}
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") {
			return nil
		}
		dir := filepath.Dir(path)
		switch {
		case name == ProjectFile:
			n, err := loadLayerFile(path)
			if err != nil {
				return err
			}
			if videos := mappingValue(n, "videos"); videos != nil {
				for i := 0; i+1 < len(videos.Content); i += 2 {
					add(Video{Name: videos.Content[i].Value, Dir: dir})
				}
			}
			if src := sourceDir(n, path); src != "" {
				suffixes, err := sourceSuffixes(n, path)
				if err != nil {
					return err
				}
				found, err := scanSources(src, suffixes)
				if err != nil {
					return fmt.Errorf("%s: %w", path, err)
				}
				busy, err := settling(found, time.Now())
				if err != nil {
					return fmt.Errorf("%s: %w", path, err)
				}
				if err := checkMetadataNames(src, found); err != nil {
					return err
				}
				for _, name := range slices.Sorted(maps.Keys(found)) {
					s, v := found[name], Video{Name: name, Dir: dir}
					switch {
					case s.conflict != nil:
						slog.Warn("Skipping an ambiguous video", "video", name, "dir", src, "err", s.conflict)
						skip[v] = true
					case busy[name]:
						slog.Warn("Skipping a video that may still be being written", "video", name, "dir", src)
						skip[v] = true
					default:
						add(v)
					}
				}
			}
		case strings.HasSuffix(name, SidecarSuffix):
			add(Video{Name: strings.TrimSuffix(name, SidecarSuffix), Dir: dir})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	videos = slices.DeleteFunc(videos, func(v Video) bool { return skip[v] })
	slices.SortFunc(videos, func(a, b Video) int {
		return strings.Compare(filepath.Join(a.Dir, a.Name), filepath.Join(b.Dir, b.Name))
	})
	return videos, nil
}

// checkMetadataNames warns of entries in dir's metadata file for videos
// that aren't there, as after a rename.
func checkMetadataNames(dir string, found map[string]*scanned) error {
	n, err := loadMetadata(dir)
	if err != nil || n == nil {
		return err
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if name := n.Content[i].Value; found[name] == nil {
			slog.Warn("Metadata for a video that isn't there", "video", name, "file", filepath.Join(dir, MetadataFile))
		}
	}
	return nil
}

// AdHoc describes a video given only as source files on the command
// line. It is named after the first file and lives in its directory;
// the files become sources "0", "1", ... in that order.
func AdHoc(files []string) (Video, map[string]any, error) {
	if len(files) == 0 {
		return Video{}, nil, fmt.Errorf("no source files")
	}
	if len(files) > 10 {
		return Video{}, nil, fmt.Errorf("at most 10 source files")
	}
	sources := map[string]any{}
	for i, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			return Video{}, nil, err
		}
		sources[fmt.Sprint(i)] = abs
	}
	first := sources["0"].(string)
	v := Video{
		Name: strings.TrimSuffix(filepath.Base(first), filepath.Ext(first)),
		Dir:  filepath.Dir(first),
	}
	return v, map[string]any{"sources": sources}, nil
}
