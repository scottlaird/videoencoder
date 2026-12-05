package main

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
	"github.com/scottlaird/videoencoder/internal/plan"
	"github.com/scottlaird/videoencoder/internal/publish"
)

// packageTask is the name of the task that turns r's encodes into what
// it publishes: packaging a stream, or putting a files output's files
// in place.
func packageTask(r *config.Resolved) string {
	if r.Output == config.OutputFiles {
		return "files"
	}
	return "package"
}

// placement is one encode of a files output and its file's name.
type placement struct {
	j    *ffmpeg.Job
	file string
}

// placeFiles puts a files output's encodes in streamdir under their
// file names, as hard links to the encodes (or copies, if streamdir is
// on another filesystem), and copies the sources too for copy_sources.
// It returns the names, for the stream's file list.
func placeFiles(r *config.Resolved, sources []plan.Source, placed []placement) ([]string, error) {
	var names []string
	for _, p := range placed {
		if err := publish.LinkOrCopy(p.j.Result(), filepath.Join(r.Streamdir, filepath.FromSlash(p.file))); err != nil {
			return nil, fmt.Errorf("putting %s in place: %w", p.file, err)
		}
		names = append(names, p.file)
	}
	if r.CopySources {
		srcFiles, err := copySources(r.Streamdir, sources)
		if err != nil {
			return nil, err
		}
		names = append(names, srcFiles...)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no files: no rendition has been built yet")
	}
	return names, nil
}

// stepFiles is placeFiles, reported as r's packaging task.
func stepFiles(ctx context.Context, r *config.Resolved, sources []plan.Source, placed []placement) ([]string, error) {
	var names []string
	err := step(ctx, r.Name, packageTask(r), func() error {
		var err error
		names, err = placeFiles(r, sources, placed)
		return err
	})
	if err != nil {
		return nil, err
	}
	slog.Info("Files in place", "video", r.Name, "dir", r.Streamdir, "files", len(names))
	return names, nil
}
