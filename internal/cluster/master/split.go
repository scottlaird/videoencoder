package master

import (
	"cmp"
	"context"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

// Stage is one source's stale renditions, which a local run encodes
// with a single ffmpeg so the source is decoded once.
type Stage struct {
	// Width and Height are the source's frame size, and Frames how many
	// frames it has.
	Width, Height int
	Frames        float64
	// Outputs are each rendition's output options, without the path.
	Outputs [][]string
}

// Splitting thresholds: a stage the fastest worker finishes within
// splitAbove stays one batch, and no batch is made smaller than
// minBatch.
const (
	splitAbove = 10 * time.Minute
	minBatch   = 5 * time.Minute
)

// Split divides s into batches, each to run as its own task, and
// returns each batch's indices into s.Outputs, in order. A stage is
// split when it's big enough to pay for decoding the source again on
// another worker; see splitStage.
//
// Just after the master starts, workers are still coming back, so it
// waits until AdoptGrace has passed before looking at them. That keeps
// a resumed goal's batches the same as before the restart, so its
// running tasks are adopted rather than started again.
func (m *Master) Split(ctx context.Context, s Stage) [][]int {
	m.mu.Lock()
	wait := m.leaseFrom.Sub(m.now())
	m.mu.Unlock()
	if wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}
	}
	m.mu.Lock()
	now := m.now()
	var caps []api.Caps
	for _, w := range m.workers {
		if w.connected(now) {
			caps = append(caps, w.Caps)
		}
	}
	m.mu.Unlock()
	batches := splitStage(s, caps)
	if len(batches) > 1 {
		sizes := make([]int, len(batches))
		for i, b := range batches {
			sizes[i] = len(b)
		}
		slog.Info("Splitting a ladder", "renditions", len(s.Outputs), "batches", sizes, "workers", len(caps))
	}
	return batches
}

// speeds are rough encoding speeds on a typical 16-thread worker, in
// megapixel-frames per second, by encoder family: enough to tell a
// stage of minutes from one of hours. Later they're learned from what
// workers report.
var speeds = []struct {
	match string
	mpx   float64
}{
	{"svtav1", 80}, {"aom", 20}, {"rav1e", 20}, {"x265", 60}, {"x264", 300},
}

const (
	decodeSpeed   = 2000 // decoding the source
	hardwareSpeed = 800  // any hardware encoder
	defaultSpeed  = 100
)

// encodeSeconds estimates how long an output with options o takes to
// encode frames frames of a source height high.
func encodeSeconds(o outputOpts, srcHeight int, frames float64) float64 {
	h := o.height
	if h <= 0 {
		h = srcHeight
	}
	mpx := float64(h) * float64(h) * 16 / 9 / 1e6 * frames
	switch {
	case o.video == "":
		return 0
	case o.still:
		return 1
	case api.DeviceKind(o.video) != "":
		return mpx / hardwareSpeed
	}
	for _, s := range speeds {
		if strings.Contains(o.video, s.match) {
			return mpx / s.mpx
		}
	}
	return mpx / defaultSpeed
}

// splitItem is renditions that stay together: one software rendition,
// or every rendition for one kind of hardware device, so they share
// its sessions rather than each holding one.
type splitItem struct {
	outputs []int
	seconds float64
	needs   api.Needs // without decoding
}

// splitStage divides s into batches for workers with caps:
//
//  1. Its cost is one decode plus each rendition's encode.
//  2. If that's within splitAbove, or fewer than two workers can run
//     any of it, it stays one batch.
//  3. Otherwise it's split into k batches, k the number of workers
//     that can run some of it, capped so each batch is at least
//     minBatch of work. Each extra batch costs one more decode.
//  4. Hardware renditions are grouped by device kind; then groups and
//     software renditions, largest first, each go onto the batch with
//     the least work that some worker could run with it added.
//  5. A batch no worker has the memory for is split further, down to
//     one item.
func splitStage(s Stage, caps []api.Caps) [][]int {
	decode := float64(s.Width) * float64(s.Height) * s.Frames / 1e6 / decodeSpeed
	items := splitItems(s)
	total := decode
	for _, it := range items {
		total += it.seconds
	}
	eligible := 0
	for _, c := range caps {
		if slices.ContainsFunc(items, func(it splitItem) bool { return canRunCaps(it.needs, c) }) {
			eligible++
		}
	}
	k := min(eligible, len(items), int(total/minBatch.Seconds()))
	var batches [][]splitItem
	if total <= splitAbove.Seconds() || k < 2 {
		batches = [][]splitItem{items}
	} else {
		batches = lpt(items, k, decode, caps)
	}
	// Split any batch too big for every worker's memory.
	for i := 0; i < len(batches); i++ {
		b := batches[i]
		if len(b) < 2 || fitsSomeWorker(b, caps) {
			continue
		}
		halves := lpt(b, 2, decode, nil)
		batches[i] = halves[0]
		batches = append(batches, halves[1:]...)
		i-- // check the first half again
	}
	out := make([][]int, 0, len(batches))
	for _, b := range batches {
		var idx []int
		for _, it := range b {
			idx = append(idx, it.outputs...)
		}
		if len(idx) == 0 {
			continue
		}
		slices.Sort(idx)
		out = append(out, idx)
	}
	slices.SortFunc(out, func(a, b []int) int { return cmp.Compare(a[0], b[0]) })
	return out
}

// splitItems groups s's outputs into items.
func splitItems(s Stage) []splitItem {
	var items []splitItem
	byKind := map[string]int{} // device kind → index in items
	for i, opts := range s.Outputs {
		o := outputOf(opts)
		secs := encodeSeconds(o, s.Height, s.Frames)
		n := needsOf(append(slices.Clone(opts), "out"), func(a string) bool { return a == "out" })
		// Take decoding back out: a batch pays for it once.
		n.Resources.Threads -= 2
		n.Resources.MemoryGB -= 1
		if kind := api.DeviceKind(o.video); kind != "" {
			if j, ok := byKind[kind]; ok {
				it := &items[j]
				it.outputs = append(it.outputs, i)
				it.seconds += secs
				it.needs = combine(it.needs, n)
				continue
			}
			byKind[kind] = len(items)
		}
		items = append(items, splitItem{outputs: []int{i}, seconds: secs, needs: n})
	}
	return items
}

// lpt places items, largest first, onto k batches, each starting with
// decode seconds of work: each goes onto the least loaded batch that
// some worker in caps could run with it added (any batch, if caps is
// nil), or onto a new batch if none could.
func lpt(items []splitItem, k int, decode float64, caps []api.Caps) [][]splitItem {
	sorted := slices.Clone(items)
	slices.SortStableFunc(sorted, func(a, b splitItem) int { return cmp.Compare(b.seconds, a.seconds) })
	batches := make([][]splitItem, k)
	load := make([]float64, k)
	needs := make([]api.Needs, k)
	for _, it := range sorted {
		best := -1
		for i := range batches {
			if caps != nil && !slices.ContainsFunc(caps, func(c api.Caps) bool { return canRunCaps(combine(needs[i], it.needs), c) }) {
				continue
			}
			if best < 0 || load[i] < load[best] {
				best = i
			}
		}
		if best < 0 {
			batches = append(batches, nil)
			load = append(load, decode)
			needs = append(needs, api.Needs{})
			best = len(batches) - 1
		}
		batches[best] = append(batches[best], it)
		load[best] += it.seconds
		needs[best] = combine(needs[best], it.needs)
	}
	return slices.DeleteFunc(batches, func(b []splitItem) bool { return len(b) == 0 })
}

// fitsSomeWorker reports whether some worker has the memory for batch
// b, decoding included. With no workers known, everything fits.
func fitsSomeWorker(b []splitItem, caps []api.Caps) bool {
	if len(caps) == 0 {
		return true
	}
	mem := 1.0 // decoding
	for _, it := range b {
		mem += it.needs.Resources.MemoryGB
	}
	return slices.ContainsFunc(caps, func(c api.Caps) bool { return c.Budget.MemoryGB <= 0 || mem <= c.Budget.MemoryGB })
}

// canRunCaps is canRunLocked for caps alone: a worker that reports no
// encoders predates capabilities and runs anything.
func canRunCaps(n api.Needs, c api.Caps) bool {
	return len(c.Encoders) == 0 || n.CanRun(c)
}

// combine is what a and b need together.
func combine(a, b api.Needs) api.Needs {
	encs := slices.Clone(a.Encoders)
	for _, e := range b.Encoders {
		if !slices.Contains(encs, e) {
			encs = append(encs, e)
		}
	}
	slices.Sort(encs)
	r := a.Resources.Add(b.Resources)
	r.MemoryGB = math.Round(r.MemoryGB*10) / 10
	return api.Needs{Encoders: encs, Resources: r}
}
