package master

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
)

// Runner is an ffmpeg.ProgressRunner that runs ffmpeg commands on
// workers and anything else (the packager, image tools) here, on the
// master.
//
// It relies on how ffmpeg.Batch names partial outputs: each output
// argument contains ".partial-<Tag>". Every attempt on a worker writes
// ".partial-<attempt>" instead, so two attempts never share a file;
// when one succeeds, the master renames its partials to the names the
// batch expects, and the batch renames them into place as it does for
// a local run. Only the master ever moves a file to its final name.
type Runner struct {
	M     *Master
	Local ffmpeg.Runner
	// Tag is the batch's partial tag; "" means ffmpeg.DefaultTag().
	Tag string
}

func (r *Runner) Run(ctx context.Context, argv []string) error {
	return r.RunProgress(ctx, argv, 0, nil)
}

// RunProgress runs argv on a worker if it's an ffmpeg command, and
// here otherwise.
func (r *Runner) RunProgress(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress)) error {
	if len(argv) == 0 || filepath.Base(argv[0]) != "ffmpeg" {
		if pr, ok := r.Local.(ffmpeg.ProgressRunner); ok && progress != nil {
			return pr.RunProgress(ctx, argv, total, progress)
		}
		return r.Local.Run(ctx, argv)
	}
	spec, outs, err := r.task(argv[1:], total)
	if err != nil {
		return err
	}
	for _, o := range outs {
		sweepPartials(filepath.Dir(o.final), time.Now().Add(-partialMaxAge))
	}
	var hb func(api.Heartbeat)
	if progress != nil {
		hb = func(h api.Heartbeat) {
			progress(ffmpeg.Progress{Encoded: h.Encoded, Total: h.Total, Elapsed: h.Elapsed})
		}
	}
	attempt, err := r.M.RunTask(ctx, label(outs), spec, hb)
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range outs {
		from := strings.Replace(o.attempt, api.Attempt, attempt, 1)
		os.RemoveAll(o.final)
		if err := os.Rename(from, o.final); err != nil {
			errs = append(errs, fmt.Errorf("collecting %s from the worker: %w", filepath.Base(o.final), err))
		}
	}
	return errors.Join(errs...)
}

// output is one partial a command writes: the name the batch expects,
// and the attempt's name with api.Attempt in it.
type output struct {
	final, attempt string
}

// task turns ffmpeg's arguments into a task, with paths by logical
// root and partial outputs named per attempt.
func (r *Runner) task(args []string, total time.Duration) (api.Task, []output, error) {
	tag := r.Tag
	if tag == "" {
		tag = ffmpeg.DefaultTag()
	}
	marker, attemptMarker := ".partial-"+tag, ".partial-"+api.Attempt
	spec := api.Task{Tool: "ffmpeg", Total: total}
	var outs []output
	for i, a := range args {
		if k := strings.Index(a, marker); k >= 0 {
			// The partial is the file, or for an image sequence the
			// directory, whose name holds the marker.
			end, dir := len(a), false
			if slash := strings.IndexByte(a[k:], '/'); slash >= 0 {
				end, dir = k+slash, true
			}
			o := output{final: a[:end], attempt: strings.Replace(a[:end], marker, attemptMarker, 1)}
			outs = append(outs, o)
			spec.Partials = append(spec.Partials, api.Tokenize(r.M.Paths, o.attempt))
			if dir {
				spec.Dirs = append(spec.Dirs, api.Tokenize(r.M.Paths, o.attempt))
			}
			a = strings.Replace(a, marker, attemptMarker, 1)
		}
		t := api.Tokenize(r.M.Paths, a)
		if filepath.IsAbs(t) {
			return api.Task{}, nil, fmt.Errorf("%s isn't under any logical root in this host's paths:, so workers can't find it", a)
		}
		if i > 0 && args[i-1] == "-i" {
			if st, err := os.Stat(a); err == nil && st.Mode().IsRegular() {
				spec.Inputs = append(spec.Inputs, api.Input{Path: t, Size: st.Size()})
			}
		}
		spec.Args = append(spec.Args, t)
	}
	if len(outs) == 0 {
		return api.Task{}, nil, errors.New("an ffmpeg command with no partial outputs can't run on a worker")
	}
	spec.Needs = needsOf(args, func(a string) bool { return strings.Contains(a, marker) })
	return spec, outs, nil
}

// label names a task by its outputs, for people.
func label(outs []output) string {
	s := filepath.Base(outs[0].final)
	if i := strings.Index(s, ".partial-"); i >= 0 {
		s = s[:i]
	}
	if len(outs) > 1 {
		s += fmt.Sprintf(" +%d", len(outs)-1)
	}
	return s
}

// partialMaxAge is how long a partial output goes unmodified before the
// master takes it for the leftover of a worker that died: ffmpeg
// writes to a running task's partials continually.
const partialMaxAge = 24 * time.Hour

// sweepPartials deletes partial outputs in dir last modified before
// cutoff.
func sweepPartials(dir string, cutoff time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.Contains(e.Name(), ".partial-") {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		slog.Info("Removing an abandoned partial output", "path", filepath.Join(dir, e.Name()), "modified", info.ModTime())
		os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}
