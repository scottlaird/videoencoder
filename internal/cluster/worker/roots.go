package worker

import (
	"context"
	"log/slog"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/config"
)

// Reachable reports whether dir looks like a mounted tree: a directory
// with something in it. An empty directory is most likely the mount
// point of a share that isn't mounted, and a task written there would
// land on this host's own disk.
func Reachable(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	return err == nil && len(names) > 0
}

// ReachableRoots are the roots of paths whose directories are
// Reachable, sorted.
func ReachableRoots(paths config.Paths) []string {
	var roots []string
	for _, root := range slices.Sorted(maps.Keys(paths)) {
		if Reachable(paths[root]) {
			roots = append(roots, root)
		}
	}
	return roots
}

// roots are the roots the worker offers the master: those it can
// reach now. It logs a root it can't reach, once each time that
// changes.
func (w *Worker) roots() []string {
	roots := ReachableRoots(w.Paths)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.offered == nil || !slices.Equal(*w.offered, roots) {
		for _, root := range slices.Sorted(maps.Keys(w.Paths)) {
			if !slices.Contains(roots, root) {
				slog.Warn("A root's directory is missing or empty, as if not mounted; taking none of its tasks", "root", root, "dir", w.Paths[root])
			}
		}
		w.offered = &roots
	}
	return roots
}

// rootsLoop checks the roots every RootsEvery, and says hello again
// when one comes or goes, as when a share is mounted.
func (w *Worker) rootsLoop(ctx context.Context) {
	every := w.RootsEvery
	if every <= 0 {
		every = time.Minute
	}
	for api.Sleep(ctx, every) == nil {
		w.mu.Lock()
		was := w.offered
		w.mu.Unlock()
		if was == nil {
			continue // no hello yet
		}
		if now := ReachableRoots(w.Paths); !slices.Equal(*was, now) {
			slog.Info("This worker's reachable roots changed; telling the master", "roots", now)
			w.askRehello()
		}
	}
}
