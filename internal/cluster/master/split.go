package master

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"math"
	"slices"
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
	splitAbove = time.Minute
	minBatch   = 30 * time.Second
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
	var ws []splitWorker
	for _, w := range m.workers {
		if m.availableLocked(w, now) {
			ws = append(ws, splitWorker{caps: w.usableCaps(), speeds: maps.Clone(m.learned.Speeds[w.Name])})
		}
	}
	mem := m.memoryLocked
	m.mu.Unlock()
	batches := splitStage(s, ws, func(e string, h int) float64 {
		m.mu.Lock()
		defer m.mu.Unlock()
		return mem(e, h)
	})
	if len(batches) > 1 {
		sizes := make([]int, len(batches))
		for i, b := range batches {
			sizes[i] = len(b)
		}
		slog.Info("Splitting a ladder", "renditions", len(s.Outputs), "batches", sizes, "workers", len(ws))
	}
	return batches
}

// splitWorker is a worker as splitting sees it: what it can run, and
// how fast it is by family where that's been learned (see
// factorLocked).
type splitWorker struct {
	caps   api.Caps
	speeds map[string]float64
}

// seconds estimates how long work takes w.
func (w splitWorker) seconds(work Work) float64 {
	s := 0.0
	for f, v := range work {
		sp, ok := w.speeds[f]
		if !ok || sp <= 0 {
			sp = seedFactor(w.caps, f)
		}
		s += v / sp
	}
	return s
}

// splitItem is renditions that stay together: one software rendition,
// or every rendition for one kind of hardware device, so they share
// its sessions rather than each holding one.
type splitItem struct {
	outputs []int
	work    Work
	seconds float64   // on a typical worker
	needs   api.Needs // without decoding
}

// splitStage divides s into batches for workers with caps:
//
//  1. Its cost is one decode plus each rendition's encode.
//  2. If the fastest worker that can run it all would take no more
//     than splitAbove, or fewer than two workers can run any of it, it
//     stays one batch.
//  3. Otherwise it's split into k batches, k the number of workers
//     that can run some of it, capped so each batch is at least
//     minBatch of work. Each extra batch costs one more decode.
//  4. Hardware renditions are grouped by device kind; then groups and
//     software renditions, largest first, each go onto the batch with
//     the least work that some worker could run with it added.
//  5. A batch no worker has the memory for is split further, down to
//     one item.
//
// mem is memoryFor, with what's been learned; nil means memoryFor.
func splitStage(s Stage, ws []splitWorker, mem func(string, int) float64) [][]int {
	src := source{width: s.Width, height: s.Height, frames: s.Frames}
	decode := workOf(nil, nil, src)["decode"]
	items := splitItems(s, src, mem)
	all := Work{"decode": decode}
	var allNeeds api.Needs
	for _, it := range items {
		for f, v := range it.work {
			all[f] += v
		}
		allNeeds = combine(allNeeds, it.needs)
	}
	total := total(all)
	// The fastest worker that can run the whole stage.
	fastest := math.Inf(1)
	eligible := 0
	var caps []api.Caps
	for _, w := range ws {
		caps = append(caps, w.caps)
		if slices.ContainsFunc(items, func(it splitItem) bool { return canRunCaps(it.needs, w.caps) }) {
			eligible++
		}
		if canRunCaps(allNeeds, w.caps) {
			fastest = min(fastest, w.seconds(all))
		}
	}
	if math.IsInf(fastest, 1) {
		fastest = total
	}
	k := min(eligible, len(items), int(total/minBatch.Seconds()))
	var batches [][]splitItem
	if fastest <= splitAbove.Seconds() || k < 2 {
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
func splitItems(s Stage, src source, mem func(string, int) float64) []splitItem {
	var items []splitItem
	byKind := map[string]int{} // device kind → index in items
	for i, opts := range s.Outputs {
		o := outputOf(opts)
		w := Work{}
		outputWork(w, o, src)
		secs := total(w)
		n := needsOf(append(slices.Clone(opts), "out"), func(a string) bool { return a == "out" }, source{}, mem)
		// Take decoding back out: a batch pays for it once.
		n.Resources.Threads -= minDecodeThreads
		n.Resources.MemoryGB -= 1
		if kind := api.DeviceKind(o.video); kind != "" {
			if j, ok := byKind[kind]; ok {
				it := &items[j]
				it.outputs = append(it.outputs, i)
				it.seconds += secs
				for f, v := range w {
					it.work[f] += v
				}
				it.needs = combine(it.needs, n)
				continue
			}
			byKind[kind] = len(items)
		}
		items = append(items, splitItem{outputs: []int{i}, work: w, seconds: secs, needs: n})
	}
	return items
}

// lpt places items, largest first, onto k batches, each starting with
// decode seconds of work: each goes onto the least loaded batch that
// some worker in caps could run with it added (any batch, if caps is
// nil), or onto a new batch if none could.
//
// With caps, batch i also has a memory limit: the i'th largest memory
// budget in caps. So the batches can go to k different workers, the
// smallest included, rather than all being sized for the biggest. An
// item goes onto the least loaded batch it fits within the limit of,
// or, if it fits none, the least loaded one it can run on at all.
func lpt(items []splitItem, k int, decode float64, caps []api.Caps) [][]splitItem {
	sorted := slices.Clone(items)
	slices.SortStableFunc(sorted, func(a, b splitItem) int { return cmp.Compare(b.seconds, a.seconds) })
	batches := make([][]splitItem, k)
	load := make([]float64, k)
	needs := make([]api.Needs, k)
	limit := memoryLimits(caps, k)
	for i := range load {
		load[i] = decode
	}
	for _, it := range sorted {
		best, bestFit := -1, -1
		for i := range batches {
			n := combine(needs[i], it.needs)
			if caps != nil && !slices.ContainsFunc(caps, func(c api.Caps) bool { return canRunCaps(n, c) }) {
				continue
			}
			if best < 0 || load[i] < load[best] {
				best = i
			}
			if i < len(limit) && 1+n.Resources.MemoryGB <= limit[i] && (bestFit < 0 || load[i] < load[bestFit]) {
				bestFit = i
			}
		}
		if bestFit >= 0 {
			best = bestFit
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

// memoryLimits are the memory limits of k batches for workers with
// caps: the k largest budgets, largest first, with no limit (+Inf) for
// a worker that reports none, and beyond the workers there are. With
// no caps there are none.
func memoryLimits(caps []api.Caps, k int) []float64 {
	if len(caps) == 0 {
		return nil
	}
	var budgets []float64
	for _, c := range caps {
		b := c.Budget.MemoryGB
		if b <= 0 {
			b = math.Inf(1)
		}
		budgets = append(budgets, b)
	}
	slices.SortFunc(budgets, func(a, b float64) int { return cmp.Compare(b, a) })
	limits := make([]float64, k)
	for i := range limits {
		limits[i] = math.Inf(1)
		if i < len(budgets) {
			limits[i] = budgets[i]
		}
	}
	return limits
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
