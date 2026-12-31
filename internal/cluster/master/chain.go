package master

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
)

// RunChain runs c as one task on a worker, at ctx's priority. Its
// scratch directory becomes the attempt's scratch directory on the
// worker; its outputs are written under attempt names and moved into
// place here when the task succeeds.
func (r *Runner) RunChain(ctx context.Context, c *ffmpeg.Chain) ([]int64, error) {
	if len(c.Cmds) == 0 {
		return nil, errors.New("an empty chain")
	}
	type output struct{ final, attempt string }
	var outs []output
	for _, o := range c.Outputs {
		ext := filepath.Ext(o)
		outs = append(outs, output{o, strings.TrimSuffix(o, ext) + ".partial-" + api.Attempt + ext})
	}
	// mapPath turns a path, or an argument holding paths, into the
	// task's terms.
	mapPath := func(s string) (string, error) {
		for _, o := range outs {
			s = strings.ReplaceAll(s, o.final, o.attempt)
		}
		if c.Scratch != "" {
			s = strings.ReplaceAll(s, strings.TrimSuffix(c.Scratch, "/"), api.Scratch)
		}
		t := api.Tokenize(r.M.Paths, s)
		if filepath.IsAbs(t) {
			return "", fmt.Errorf("%s isn't under any logical root in this host's paths:, so workers can't find it", s)
		}
		return t, nil
	}
	spec := api.Task{Tool: "ffmpeg", Total: c.Total}
	for i, argv := range c.Cmds {
		if len(argv) == 0 || filepath.Base(argv[0]) != "ffmpeg" {
			return nil, fmt.Errorf("chain %s: only ffmpeg commands run on workers, not %q", c.Label, argv)
		}
		var args []string
		for k, a := range argv[1:] {
			t, err := mapPath(a)
			if err != nil {
				return nil, err
			}
			if k > 0 && argv[k] == "-i" && !strings.Contains(t, api.Scratch) && !slices.ContainsFunc(spec.Inputs, func(in api.Input) bool { return in.Path == t }) {
				if st, err := os.Stat(a); err == nil && st.Mode().IsRegular() {
					spec.Inputs = append(spec.Inputs, api.Input{Path: t, Size: st.Size()})
				}
			}
			args = append(args, t)
		}
		if i == 0 {
			spec.Args = args
		} else {
			spec.Then = append(spec.Then, args)
		}
	}
	for _, o := range outs {
		t, err := mapPath(o.final)
		if err != nil {
			return nil, err
		}
		spec.Partials = append(spec.Partials, t)
	}
	for _, s := range c.Sizes {
		t, err := mapPath(s)
		if err != nil {
			return nil, err
		}
		spec.Sizes = append(spec.Sizes, t)
	}
	// What the chain needs is what its most demanding command does.
	isOutput := func(a string) bool {
		return strings.Contains(a, api.Scratch) || strings.Contains(a, api.Attempt) || a == "-"
	}
	r.M.mu.Lock()
	for _, args := range slices.Concat([][]string{spec.Args}, spec.Then) {
		spec.Needs = maxNeeds(spec.Needs, needsOf(args, isOutput, source{}, r.M.memoryLocked))
	}
	r.M.mu.Unlock()
	if slices.ContainsFunc(slices.Concat([][]string{spec.Args}, spec.Then), func(args []string) bool {
		return slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "libvmaf") })
	}) {
		spec.Needs.Encoders = append(spec.Needs.Encoders, api.VMAF)
		spec.Needs.Resources.Threads = max(spec.Needs.Resources.Threads, vmafThreads)
	}
	spec.Needs.Pin = pinFor(spec.Needs, c.Pin)
	for _, o := range outs {
		sweepPartials(filepath.Dir(o.final), time.Now().Add(-partialMaxAge))
	}
	var hb func(api.Heartbeat)
	if c.Progress != nil {
		hb = func(h api.Heartbeat) {
			c.Progress(h.Step, ffmpeg.Progress{Encoded: h.Encoded, Total: h.Total, Elapsed: h.Elapsed, Frames: h.Frames, Worker: h.Worker, Waiting: h.Worker == ""})
		}
	}
	res, err := r.M.RunTaskResult(ctx, c.Label, spec, hb)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, o := range outs {
		from := strings.Replace(o.attempt, api.Attempt, res.Attempt, 1)
		os.RemoveAll(o.final)
		if err := os.Rename(from, o.final); err != nil {
			errs = append(errs, fmt.Errorf("collecting %s from the worker: %w", filepath.Base(o.final), err))
		}
	}
	if len(res.Sizes) != len(c.Sizes) {
		errs = append(errs, fmt.Errorf("chain %s: the worker reported %d sizes, not %d", c.Label, len(res.Sizes), len(c.Sizes)))
	}
	return res.Sizes, errors.Join(errs...)
}

// pinFor is pin, if it's for a kind of device n uses.
func pinFor(n api.Needs, pin string) string {
	if _, ok := n.Resources.Sessions[api.ClassKind(pin)]; pin != "" && ok {
		return pin
	}
	return ""
}

// vmafThreads is what a scoring takes: tune runs libvmaf with four.
const vmafThreads = 4

// maxNeeds is what a task that runs a and then b needs: every encoder
// either uses, and the larger of their resources.
func maxNeeds(a, b api.Needs) api.Needs {
	out := api.Needs{Encoders: slices.Compact(slices.Sorted(slices.Values(slices.Concat(a.Encoders, b.Encoders))))}
	out.Resources.Threads = max(a.Resources.Threads, b.Resources.Threads)
	out.Resources.MemoryGB = max(a.Resources.MemoryGB, b.Resources.MemoryGB)
	for _, s := range []map[string]int{a.Resources.Sessions, b.Resources.Sessions} {
		for k, n := range s {
			if out.Resources.Sessions == nil {
				out.Resources.Sessions = map[string]int{}
			}
			out.Resources.Sessions[k] = max(out.Resources.Sessions[k], n)
		}
	}
	return out
}

// DeviceClasses are the classes of device (see api.Device.Class) that
// the available workers can run hardware encoder enc on, the class
// with the most sessions first: what a tune for enc pins its trials
// to.
func (m *Master) DeviceClasses(enc string) []string {
	kind := api.DeviceKind(enc)
	if kind == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	sessions := map[string]int{}
	for _, w := range m.workers {
		c := w.usableCaps()
		if !m.availableLocked(w, now) || !slices.Contains(c.Encoders, enc) {
			continue
		}
		for _, d := range c.Devices {
			if d.Kind == kind {
				sessions[d.Class()] += max(d.Sessions, 1)
			}
		}
	}
	classes := slices.Sorted(maps.Keys(sessions))
	slices.SortStableFunc(classes, func(a, b string) int { return sessions[b] - sessions[a] })
	return classes
}
