package master

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
)

// maxAttempts is how many times a task may fail before RunTask gives
// up. Attempts lost to an expired lease or a cancel don't count.
const maxAttempts = 3

// task is one piece of work waiting for, or leased to, a worker.
type task struct {
	key      string // spec.Key()
	label    string
	spec     api.Task // with api.Attempt placeholders
	roots    []string
	progress func(api.Heartbeat)
	// priority orders the queue: higher first, and first in, first out
	// within a priority.
	priority int

	lease    *leaseState // the current lease; nil while queued
	failures int
	// deviceFailures are failures blamed on a device, which don't
	// count until there have been maxAttempts of them.
	deviceFailures int
	exclude        map[string]bool // workers it failed on
	lastFail       string
	cancelled      bool
	done           chan taskResult // gets one result
}

type taskResult struct {
	attempt string
	sizes   []int64
	err     error
}

// TaskResult is a finished task's outcome: the winning attempt's name,
// which replaces api.Attempt in the task's paths, and the sizes its
// worker reported for the task's Sizes.
type TaskResult struct {
	Attempt string
	Sizes   []int64
}

// leaseState is one attempt at a task. A lease this master never
// issued, which a worker still runs after a master restart, is an
// orphan: task is nil until a goal asks for a task with its key.
type leaseState struct {
	id, worker, attempt string
	key, label          string
	task                *task // nil for an orphan
	started, deadline   time.Time
	progress            api.Heartbeat
	moved               time.Time // when progress last got further
	partials            []string  // on this host, for cleanup
	current             bool      // still running, as far as the master knows
	reported            bool      // the worker sent its result
	ended               time.Time

	// For orphans: when the master learned of it, and whether it
	// finished with its outputs in place, waiting to be claimed, with
	// the sizes it reported.
	orphaned  time.Time
	succeeded bool
	sizes     []int64
}

// adoptWait is how long an orphan lease waits for a goal to claim it
// before the master stops it, or deletes its finished output.
const adoptWait = 5 * time.Minute

// TaskError is a task that failed on every attempt.
type TaskError struct {
	Label  string
	Detail string // the last failure: the message and stderr's tail
}

func (e *TaskError) Error() string {
	return fmt.Sprintf("%s failed %d times on the cluster; the last time: %s", e.Label, maxAttempts, e.Detail)
}

// RunTask queues spec for a worker that maps every root it uses, and
// waits for it to finish. It returns the winning attempt's name, which
// replaces api.Attempt in the task's paths. progress, if set, gets
// each heartbeat. When ctx ends, a running attempt is told to stop.
// It's queued behind every task of its priority or higher; see
// WithPriority.
func (m *Master) RunTask(ctx context.Context, label string, spec api.Task, progress func(api.Heartbeat)) (string, error) {
	r, err := m.RunTaskResult(ctx, label, spec, progress)
	return r.Attempt, err
}

// RunTaskResult is RunTask, returning the sizes the worker reported
// as well.
func (m *Master) RunTaskResult(ctx context.Context, label string, spec api.Task, progress func(api.Heartbeat)) (TaskResult, error) {
	t := &task{key: spec.Key(), label: label, spec: spec, roots: spec.Roots(), progress: progress, priority: priorityOf(ctx), exclude: map[string]bool{}, done: make(chan taskResult, 1)}
	m.mu.Lock()
	if r, ok := m.claimOrphanLocked(t); ok {
		m.mu.Unlock()
		return r, nil
	}
	if t.lease == nil {
		t.report(api.Heartbeat{})
		i := len(m.queue)
		for i > 0 && m.queue[i-1].priority < t.priority {
			i--
		}
		m.queue = slices.Insert(m.queue, i, t)
		m.kickLocked()
	}
	m.mu.Unlock()
	select {
	case r := <-t.done:
		return TaskResult{Attempt: r.attempt, Sizes: r.sizes}, r.err
	case <-ctx.Done():
		m.mu.Lock()
		t.cancelled = true
		m.queue = slices.DeleteFunc(m.queue, func(q *task) bool { return q == t })
		m.mu.Unlock()
		return TaskResult{}, ctx.Err()
	}
}

type priorityKey struct{}

// WithPriority returns ctx carrying priority p for the tasks run with
// it: higher runs first. Tasks default to 0; a pipeline's later stages
// run at lower priorities, so they use workers its earlier stages
// leave idle without holding them up.
func WithPriority(ctx context.Context, p int) context.Context {
	return context.WithValue(ctx, priorityKey{}, p)
}

func priorityOf(ctx context.Context) int {
	p, _ := ctx.Value(priorityKey{}).(int)
	return p
}

// kickLocked wakes every waiting lease request.
func (m *Master) kickLocked() {
	close(m.kick)
	m.kick = make(chan struct{})
}

// canRunLocked reports whether worker w could run t at all: it maps
// every root t uses and has every encoder and kind of device it needs.
// A worker that reported no encoders is assumed to have them all.
func canRunLocked(t *task, w *workerState) bool {
	for _, r := range t.roots {
		if !slices.Contains(w.Roots, r) {
			return false
		}
	}
	return len(w.Caps.Encoders) == 0 || t.spec.Needs.CanRun(w.usableCaps())
}

// usableCaps are w's caps without the devices it has quarantined.
func (w *workerState) usableCaps() api.Caps {
	if len(w.quarantined) == 0 {
		return w.Caps
	}
	c := w.Caps
	c.Devices = slices.DeleteFunc(slices.Clone(c.Devices), func(d api.Device) bool {
		return slices.ContainsFunc(w.quarantined, func(q api.Device) bool { return q.Kind == d.Kind && q.Path == d.Path })
	})
	return c
}

// eligibleLocked reports whether worker w, asking with req, may take t
// now: it can run it, has room for it (or is idle and has the memory
// for it, or no worker has, so a task bigger than any worker still runs
// somewhere), and hasn't failed it before unless no other connected
// worker can run it.
func (m *Master) eligibleLocked(t *task, w *workerState, req api.LeaseRequest) bool {
	if !canRunLocked(t, w) {
		return false
	}
	if !fitsFree(t.spec.Needs.Resources, req.Free, w.Caps.Budget) && (!req.Idle || !m.bigEnoughLocked(t, w)) {
		return false
	}
	if !t.exclude[w.Name] {
		return true
	}
	now := m.now()
	for _, o := range m.workers {
		if o != w && !t.exclude[o.Name] && m.availableLocked(o, now) && canRunLocked(t, o) {
			return false
		}
	}
	return true
}

// bigEnoughLocked reports whether idle worker w should take t, which
// doesn't fit in what it has free: t's memory fits w's whole budget,
// or no other worker that could run it has a bigger memory budget.
// Threads are left out: too many only slows a task, while too little
// memory gets it killed, or the host swapping. A task bigger than every
// worker goes to the biggest, waiting for it if it's busy.
func (m *Master) bigEnoughLocked(t *task, w *workerState) bool {
	need, have := t.spec.Needs.Resources.MemoryGB, w.Caps.Budget.MemoryGB
	if have <= 0 || need <= have {
		return true
	}
	now := m.now()
	for _, o := range m.workers {
		if o != w && !t.exclude[o.Name] && m.availableLocked(o, now) && canRunLocked(t, o) && o.Caps.Budget.MemoryGB > have {
			return false
		}
	}
	return true
}

// fitsFree reports whether need fits in free, what's left of budget:
// memory and device sessions exactly, and threads with api.ThreadSlack
// of the budget to spare, counting a task as no more threads than the
// whole budget, since it can't run more at once than that.
func fitsFree(need, free, budget api.Resources) bool {
	if budget.Threads > 0 {
		need.Threads = min(need.Threads, budget.Threads)
		free.Threads += api.ThreadSlack * budget.Threads
	}
	return need.Fits(free)
}

// holdWithin is how close to the best estimate a worker's must be for
// it to take a task: a worker more than 25% slower (cost included)
// leaves it for the better one.
const holdWithin = 1.25

// preferredLocked reports whether w should take t, the i'th queued
// task, now rather than leave it for another worker that would finish
// it sooner. Each worker's estimate is when it would be free for t,
// plus how long t takes it at its learned speed, times its cost. A busy
// worker is passed over when an earlier queued task could run on it:
// it would take that one first, so t isn't held for it, and several
// tasks don't all wait on one worker. Tasks of unknown work go to
// whoever asks.
func (m *Master) preferredLocked(t *task, i int, w *workerState) bool {
	if len(t.spec.Work) == 0 {
		return true
	}
	now := m.now()
	mine := m.secondsLocked(w, t.spec.Work) * w.Cost
	for _, o := range m.workers {
		if o == w || t.exclude[o.Name] || !m.availableLocked(o, now) || !canRunLocked(t, o) {
			continue
		}
		freeIn := m.freeInLocked(o, t, now)
		if freeIn > 0 && slices.ContainsFunc(m.queue[:i], func(e *task) bool { return !e.exclude[o.Name] && canRunLocked(e, o) }) {
			continue
		}
		theirs := freeIn + m.secondsLocked(o, t.spec.Work)*o.Cost
		if mine > holdWithin*theirs {
			return false
		}
	}
	return true
}

// freeInLocked estimates how many seconds until worker o could start
// t: none if it's asking for work with room for t, or between
// requests with nothing running; otherwise when its soonest task
// should end, taking a task that overruns its estimate to have a
// tenth of it left. +Inf if nothing it runs has an estimate.
func (m *Master) freeInLocked(o *workerState, t *task, now time.Time) float64 {
	if p := o.pending; p != nil && (p.Idle || fitsFree(t.spec.Needs.Resources, p.Free, o.Caps.Budget)) {
		return 0
	}
	soonest, running := math.Inf(1), false
	for _, ls := range m.leases {
		if !ls.current || ls.worker != o.Name {
			continue
		}
		running = true
		if ls.task == nil || len(ls.task.spec.Work) == 0 {
			continue
		}
		est := m.secondsLocked(o, ls.task.spec.Work)
		soonest = min(soonest, max(est-now.Sub(ls.started).Seconds(), est/10))
	}
	if !running && o.pending == nil {
		return 0
	}
	return soonest
}

// nextLocked takes the first queued task w may run, and should rather
// than leave for a better worker, and leases it.
func (m *Master) nextLocked(w *workerState, req api.LeaseRequest) *api.Lease {
	if w.paused || w.draining || m.stalledLocked(w.Name) {
		return nil
	}
	i := -1
	for j, t := range m.queue {
		if m.eligibleLocked(t, w, req) && m.preferredLocked(t, j, w) {
			i = j
			break
		}
	}
	if i < 0 {
		return nil
	}
	t := m.queue[i]
	m.queue = slices.Delete(m.queue, i, i+1)
	id := newLeaseID()
	attempt := w.Name + "-" + id
	sub := func(ss []string) []string {
		out := make([]string, len(ss))
		for i, s := range ss {
			out[i] = strings.ReplaceAll(s, api.Attempt, attempt)
		}
		return out
	}
	spec := t.spec
	spec.Args, spec.Dirs, spec.Partials, spec.Sizes = sub(spec.Args), sub(spec.Dirs), sub(spec.Partials), sub(spec.Sizes)
	if spec.Then != nil {
		spec.Then = make([][]string, len(t.spec.Then))
		for i, args := range t.spec.Then {
			spec.Then[i] = sub(args)
		}
	}
	now := m.now()
	ls := &leaseState{id: id, worker: w.Name, attempt: attempt, key: t.key, label: t.label, task: t, started: now, moved: now, deadline: now.Add(m.ttl), current: true}
	for _, p := range spec.Partials {
		if local, err := api.Detokenize(m.Paths, p); err == nil {
			ls.partials = append(ls.partials, local)
		}
	}
	t.lease = ls
	m.leases[id] = ls
	slog.Info("Leased a task", "task", t.label, "worker", w.Name, "lease", id)
	t.report(api.Heartbeat{Worker: w.Name})
	return &api.Lease{ID: id, Key: t.key, Label: t.label, Task: spec}
}

func newLeaseID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// requeueLocked puts t back at the front of its priority's tasks.
func (m *Master) requeueLocked(t *task) {
	t.lease = nil
	t.report(api.Heartbeat{})
	i := slices.IndexFunc(m.queue, func(q *task) bool { return q.priority <= t.priority })
	if i < 0 {
		i = len(m.queue)
	}
	m.queue = slices.Insert(m.queue, i, t)
	m.kickLocked()
}

// report passes hb to t's progress function, if it has one: the master
// calls it, with its lock held, when t is leased (hb names the worker)
// and when it goes back on the queue (hb is empty). A progress function
// mustn't call into the master.
func (t *task) report(hb api.Heartbeat) {
	if t.progress != nil {
		t.progress(hb)
	}
}

// finishLocked delivers t's result.
func (m *Master) finishLocked(t *task, r taskResult) {
	t.lease = nil
	t.done <- r
}

// leaseFor finds the caller's lease from the request path.
func (m *Master) leaseForLocked(r *http.Request, id pki.Identity) (*leaseState, *api.Error) {
	ls := m.leases[r.PathValue("id")]
	if ls == nil || ls.worker != id.Name {
		return nil, api.Errorf(http.StatusConflict, "no_lease", "no lease %s for %s", r.PathValue("id"), id.Name)
	}
	if wk := m.workers[id.Name]; wk != nil {
		wk.LastSeen = m.now()
	}
	return ls, nil
}

func (m *Master) heartbeat(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	var hb api.Heartbeat
	if e := decode(r, &hb); e != nil {
		return e
	}
	m.mu.Lock()
	ls, e := m.leaseForLocked(r, id)
	if e != nil {
		m.mu.Unlock()
		return e
	}
	hb.Worker = ls.worker
	action := api.HeartbeatOK
	var progress func(api.Heartbeat)
	switch {
	case !ls.current:
		action = api.HeartbeatLost
	case ls.task == nil && m.now().Sub(ls.orphaned) > m.adoptWait:
		slog.Info("No goal claimed an orphaned task; stopping it", "task", ls.label, "worker", ls.worker)
		ls.current, ls.ended = false, m.now()
		action = api.HeartbeatLost
	case ls.task == nil:
		ls.deadline = m.now().Add(m.ttl)
		hb = m.progressLocked(ls, hb)
	case ls.task.cancelled:
		action = api.HeartbeatCancel
	default:
		ls.deadline = m.now().Add(m.ttl)
		hb = m.progressLocked(ls, hb)
		progress = ls.task.progress
	}
	m.mu.Unlock()
	if progress != nil {
		progress(hb)
	}
	api.WriteJSON(w, http.StatusOK, api.HeartbeatReply{Action: action})
	return nil
}

// progressLocked records hb as ls's progress, and returns it with
// Stalled filled in. A stalled task is only flagged, and its worker
// given nothing new: whatever wedged it would likely wedge the next
// task too, but it may yet recover, so nothing is stopped.
func (m *Master) progressLocked(ls *leaseState, hb api.Heartbeat) api.Heartbeat {
	now, was := m.now(), ls.progress
	hb.Stalled = 0
	if hb.Step != was.Step || hb.Encoded != was.Encoded {
		ls.moved = now
	} else if still := now.Sub(ls.moved); still >= m.stallAfter {
		hb.Stalled = still
	}
	ls.progress = hb
	switch {
	case hb.Stalled > 0 && was.Stalled == 0:
		slog.Warn("A task has stalled; giving its worker nothing new until it moves or ends", "task", ls.label, "worker", ls.worker, "lease", ls.id,
			"no_progress_for", hb.Stalled.Round(time.Second), "encoded", hb.Encoded.Round(time.Second), "total", hb.Total.Round(time.Second))
		// Tasks held back for this worker can go to others.
		m.kickLocked()
	case hb.Stalled == 0 && was.Stalled > 0:
		slog.Info("A stalled task is moving again", "task", ls.label, "worker", ls.worker, "lease", ls.id)
		m.kickLocked()
	}
	return hb
}

// stalledLocked reports whether worker is running a stalled task.
func (m *Master) stalledLocked(worker string) bool {
	for _, ls := range m.leases {
		if ls.current && ls.worker == worker && ls.progress.Stalled > 0 {
			return true
		}
	}
	return false
}

func (m *Master) complete(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	var c api.Complete
	if e := decode(r, &c); e != nil {
		return e
	}
	m.mu.Lock()
	ls, e := m.leaseForLocked(r, id)
	if e != nil {
		m.mu.Unlock()
		return e
	}
	wasCurrent := ls.current
	var stale []string
	switch {
	case ls.reported:
		// A retry of a report already handled.
	case ls.current && ls.task == nil:
		// An orphan: keep its output for the goal that wants it.
		ls.current, ls.ended, ls.reported, ls.succeeded, ls.sizes = false, m.now(), true, true, c.Sizes
		slog.Info("An orphaned task finished; holding its output for its goal", "task", ls.label, "worker", id.Name)
	case ls.current && !ls.task.cancelled:
		ls.current, ls.ended, ls.reported = false, m.now(), true
		if wk := m.workers[id.Name]; wk != nil {
			wk.Finished++
		}
		attrs := []any{"task", ls.label, "worker", id.Name, "elapsed", c.Elapsed.Round(time.Second)}
		if c.FPS > 0 {
			attrs = append(attrs, "fps", c.FPS)
		}
		slog.Info("Task done", attrs...)
		if wk := m.workers[id.Name]; wk != nil && len(ls.task.spec.Work) > 0 {
			m.learnSpeedLocked(wk, ls.task.spec.Work, c.Elapsed)
		}
		if c.PeakRSS > 0 {
			m.learnMemoryLocked(ls.task, c.PeakRSS)
		}
		m.finishLocked(ls.task, taskResult{attempt: ls.attempt, sizes: c.Sizes})
	default:
		// Another attempt won, or the lease expired, or the task was
		// cancelled: this one's output isn't wanted.
		ls.current, ls.reported = false, true
		if ls.ended.IsZero() {
			ls.ended = m.now()
		}
		stale = ls.partials
	}
	if wasCurrent {
		m.releasedLocked(ls)
	}
	m.mu.Unlock()
	if len(stale) > 0 {
		slog.Info("Discarding the output of an attempt that's no longer wanted", "task", ls.label, "worker", id.Name, "files", len(stale))
		for _, p := range stale {
			os.RemoveAll(p)
		}
	}
	api.WriteJSON(w, http.StatusOK, struct{}{})
	return nil
}

func (m *Master) fail(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	var f api.Fail
	if e := decode(r, &f); e != nil {
		return e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ls, e := m.leaseForLocked(r, id)
	if e != nil {
		return e
	}
	if !ls.current || ls.reported {
		ls.reported = true
		api.WriteJSON(w, http.StatusOK, struct{}{})
		return nil
	}
	ls.current, ls.ended, ls.reported = false, m.now(), true
	defer m.releasedLocked(ls)
	t := ls.task
	if wk := m.workers[id.Name]; wk != nil {
		wk.Failed++
	}
	if t == nil {
		slog.Info("An orphaned task failed", "task", ls.label, "worker", id.Name, "class", f.Class, "err", f.Message)
		api.WriteJSON(w, http.StatusOK, struct{}{})
		return nil
	}
	slog.Warn("Task failed", "task", t.label, "worker", id.Name, "class", f.Class, "err", f.Message)
	if f.PeakRSS > 0 {
		// It may have run out of memory: estimate more next time.
		m.learnMemoryLocked(t, f.PeakRSS)
	}
	switch {
	case t.cancelled:
		// RunTask has already returned.
	case f.Class == api.FailLost:
		m.requeueLocked(t)
	case f.Class == api.FailDevice && t.deviceFailures < maxAttempts:
		// The worker has taken the device out of use; it's probably not
		// the task's fault. Try another worker if there is one. Past a
		// few of these, they count, in case it is.
		t.deviceFailures++
		t.exclude[id.Name] = true
		t.lastFail = describeFailure(id.Name, f)
		m.requeueLocked(t)
	default:
		t.failures++
		t.exclude[id.Name] = true
		t.lastFail = describeFailure(id.Name, f)
		if t.failures >= maxAttempts {
			m.finishLocked(t, taskResult{err: &TaskError{Label: t.label, Detail: t.lastFail}})
		} else {
			m.requeueLocked(t)
		}
	}
	api.WriteJSON(w, http.StatusOK, struct{}{})
	return nil
}

// describeFailure is a failure for people: where, why, and the end of
// stderr.
func describeFailure(worker string, f api.Fail) string {
	s := fmt.Sprintf("on %s: %s", worker, f.Message)
	if tail := lastLines(f.Stderr, 10); tail != "" {
		s += "\n" + tail
	}
	return s
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// expire requeues tasks whose leases have gone a LeaseTTL without a
// heartbeat, and forgets leases that ended long ago.
func (m *Master) expire() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for id, ls := range m.leases {
		switch {
		case ls.current && now.After(ls.deadline):
			ls.current, ls.ended = false, now
			if ls.task == nil {
				continue
			}
			slog.Warn("Lease expired; requeueing the task", "task", ls.label, "worker", ls.worker, "lease", id)
			if !ls.task.cancelled {
				m.requeueLocked(ls.task)
			}
		case ls.task == nil && ls.succeeded && now.Sub(ls.ended) > m.adoptWait:
			slog.Info("No goal claimed an orphaned task's output; deleting it", "task", ls.label, "files", len(ls.partials))
			for _, p := range ls.partials {
				os.RemoveAll(p)
			}
			delete(m.leases, id)
		case !ls.current && !ls.ended.IsZero() && now.Sub(ls.ended) > time.Hour:
			delete(m.leases, id)
		}
	}
}

func (m *Master) expireLoop(ctx context.Context) {
	t := time.NewTicker(min(time.Second, m.ttl/4))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.expire()
		}
	}
}

// Running is every task leased now.
func (m *Master) Running() []api.Running {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.Running
	for _, ls := range m.leases {
		if ls.current {
			out = append(out, ls.running())
		}
	}
	slices.SortFunc(out, func(a, b api.Running) int { return a.Started.Compare(b.Started) })
	return out
}

func (ls *leaseState) running() api.Running {
	return api.Running{Lease: ls.id, Label: ls.label, Worker: ls.worker, Started: ls.started, Progress: ls.progress}
}

// Queued is how many tasks are waiting for a worker.
func (m *Master) Queued() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queue)
}

// claimOrphanLocked matches t with a lease a worker was running before
// the master restarted. A running one becomes t's lease; a finished one
// is t's result, if its outputs are still there.
func (m *Master) claimOrphanLocked(t *task) (TaskResult, bool) {
	for _, ls := range m.leases {
		if ls.task != nil || ls.key != t.key {
			continue
		}
		switch {
		case ls.current:
			slog.Info("Adopting a task a worker kept running", "task", t.label, "worker", ls.worker, "lease", ls.id)
			ls.task, ls.label, t.lease = t, t.label, ls
			return TaskResult{}, false
		case ls.succeeded:
			delete(m.leases, ls.id)
			for _, p := range ls.partials {
				if _, err := os.Stat(p); err != nil {
					slog.Warn("An orphaned task's output is missing; running it again", "task", t.label, "path", p)
					return TaskResult{}, false
				}
			}
			slog.Info("Adopting a task a worker finished while the master was away", "task", t.label, "worker", ls.worker)
			return TaskResult{Attempt: ls.attempt, Sizes: ls.sizes}, true
		}
	}
	return TaskResult{}, false
}

// helloLeasesLocked reconciles the leases a worker says it holds with
// what the master knows, and says which it may keep.
func (m *Master) helloLeasesLocked(worker string, held []api.HeldLease, reply *api.HelloReply) {
	now := m.now()
	listed := map[string]bool{}
	for _, h := range held {
		listed[h.ID] = true
	}
	// A lease the master thinks the worker holds but it doesn't list is
	// gone: requeue its task now rather than waiting for it to expire.
	for _, ls := range m.leases {
		if ls.worker != worker || !ls.current || listed[ls.id] {
			continue
		}
		ls.current, ls.ended = false, now
		if ls.task != nil && !ls.task.cancelled {
			slog.Info("Worker no longer has a lease; requeueing its task", "worker", worker, "task", ls.label)
			m.requeueLocked(ls.task)
		}
	}
	for _, h := range held {
		ls := m.leases[h.ID]
		switch {
		case ls != nil && ls.worker == worker && ls.current && (ls.task == nil || !ls.task.cancelled):
			reply.Adopt = append(reply.Adopt, h.ID)
			continue
		case ls != nil:
			reply.Kill = append(reply.Kill, h.ID)
			continue
		}
		// A lease from before the master restarted. A goal may already
		// want its task again: take it off the queue. If another worker
		// already runs it, this copy isn't needed.
		var queued *task
		dup := false
		for _, t := range m.queue {
			if t.key == h.Key && queued == nil {
				queued = t
			}
		}
		for _, o := range m.leases {
			if o.current && o.key == h.Key && o.task != nil {
				dup = true
			}
		}
		if dup || h.Key == "" {
			reply.Kill = append(reply.Kill, h.ID)
			continue
		}
		ls = &leaseState{id: h.ID, worker: worker, attempt: worker + "-" + h.ID, key: h.Key, label: h.Label,
			started: h.Started, moved: now, deadline: now.Add(m.ttl), current: true, orphaned: now}
		for _, p := range h.Partials {
			if local, err := api.Detokenize(m.Paths, p); err == nil {
				ls.partials = append(ls.partials, local)
			}
		}
		m.leases[h.ID] = ls
		if queued != nil {
			m.queue = slices.DeleteFunc(m.queue, func(t *task) bool { return t == queued })
			ls.task, ls.label, queued.lease = queued, queued.label, ls
			slog.Info("Adopting a task a worker kept running", "task", ls.label, "worker", worker, "lease", h.ID)
		} else {
			slog.Info("A worker is running a task from before the restart; holding it for its goal", "task", h.Label, "worker", worker, "lease", h.ID)
		}
		reply.Adopt = append(reply.Adopt, h.ID)
	}
}

// releasedLocked notes that ls has ended, freeing what it used, in its
// worker's open lease request, so the request can take more work
// before the worker asks again.
func (m *Master) releasedLocked(ls *leaseState) {
	wk := m.workers[ls.worker]
	if wk == nil || wk.pending == nil {
		return
	}
	if ls.task != nil {
		wk.pending.Free = wk.pending.Free.Add(ls.task.spec.Needs.Resources)
	}
	idle := true
	for _, o := range m.leases {
		if o.current && o.worker == ls.worker {
			idle = false
		}
	}
	wk.pending.Idle = idle
	m.kickLocked()
}
