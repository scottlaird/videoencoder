package master

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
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
	label    string
	spec     api.Task // with api.Attempt placeholders
	roots    []string
	progress func(api.Heartbeat)

	lease     *leaseState // the current lease; nil while queued
	failures  int
	exclude   map[string]bool // workers it failed on
	lastFail  string
	cancelled bool
	done      chan taskResult // gets one result
}

type taskResult struct {
	attempt string
	err     error
}

// leaseState is one attempt at a task.
type leaseState struct {
	id, worker, attempt string
	task                *task
	started, deadline   time.Time
	progress            api.Heartbeat
	partials            []string // on this host, for cleanup
	current             bool     // still the task's live attempt
	reported            bool     // the worker sent its result
	ended               time.Time
}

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
func (m *Master) RunTask(ctx context.Context, label string, spec api.Task, progress func(api.Heartbeat)) (string, error) {
	t := &task{label: label, spec: spec, roots: spec.Roots(), progress: progress, exclude: map[string]bool{}, done: make(chan taskResult, 1)}
	m.mu.Lock()
	m.queue = append(m.queue, t)
	m.kickLocked()
	m.mu.Unlock()
	select {
	case r := <-t.done:
		return r.attempt, r.err
	case <-ctx.Done():
		m.mu.Lock()
		t.cancelled = true
		m.queue = slices.DeleteFunc(m.queue, func(q *task) bool { return q == t })
		m.mu.Unlock()
		return "", ctx.Err()
	}
}

// kickLocked wakes every waiting lease request.
func (m *Master) kickLocked() {
	close(m.kick)
	m.kick = make(chan struct{})
}

// eligibleLocked reports whether worker w may run t.
func (m *Master) eligibleLocked(t *task, w *workerState) bool {
	for _, r := range t.roots {
		if !slices.Contains(w.Roots, r) {
			return false
		}
	}
	if !t.exclude[w.Name] {
		return true
	}
	// It failed here before: only if no other connected worker can
	// take it.
	now := m.now()
	for _, o := range m.workers {
		if o == w || t.exclude[o.Name] || !o.connected(now) {
			continue
		}
		if !slices.ContainsFunc(t.roots, func(r string) bool { return !slices.Contains(o.Roots, r) }) {
			return false
		}
	}
	return true
}

// nextLocked takes the first queued task w may run, and leases it.
func (m *Master) nextLocked(w *workerState) *api.Lease {
	i := slices.IndexFunc(m.queue, func(t *task) bool { return m.eligibleLocked(t, w) })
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
	spec.Args, spec.Dirs, spec.Partials = sub(spec.Args), sub(spec.Dirs), sub(spec.Partials)
	now := m.now()
	ls := &leaseState{id: id, worker: w.Name, attempt: attempt, task: t, started: now, deadline: now.Add(m.ttl), current: true}
	for _, p := range spec.Partials {
		if local, err := api.Detokenize(m.Paths, p); err == nil {
			ls.partials = append(ls.partials, local)
		}
	}
	t.lease = ls
	m.leases[id] = ls
	slog.Info("Leased a task", "task", t.label, "worker", w.Name, "lease", id)
	return &api.Lease{ID: id, Label: t.label, Task: spec}
}

func newLeaseID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// requeueLocked puts t back at the front of the queue.
func (m *Master) requeueLocked(t *task) {
	t.lease = nil
	m.queue = slices.Insert(m.queue, 0, t)
	m.kickLocked()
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
	action := api.HeartbeatOK
	var progress func(api.Heartbeat)
	switch {
	case !ls.current:
		action = api.HeartbeatLost
	case ls.task.cancelled:
		action = api.HeartbeatCancel
	default:
		ls.deadline = m.now().Add(m.ttl)
		ls.progress = hb
		progress = ls.task.progress
	}
	m.mu.Unlock()
	if progress != nil {
		progress(hb)
	}
	api.WriteJSON(w, http.StatusOK, api.HeartbeatReply{Action: action})
	return nil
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
	var stale []string
	switch {
	case ls.reported:
		// A retry of a report already handled.
	case ls.current && !ls.task.cancelled:
		ls.current, ls.ended, ls.reported = false, m.now(), true
		if wk := m.workers[id.Name]; wk != nil {
			wk.Finished++
		}
		slog.Info("Task done", "task", ls.task.label, "worker", id.Name, "elapsed", c.Elapsed.Round(time.Second))
		m.finishLocked(ls.task, taskResult{attempt: ls.attempt})
	default:
		// Another attempt won, or the lease expired, or the task was
		// cancelled: this one's output isn't wanted.
		ls.current, ls.reported = false, true
		if ls.ended.IsZero() {
			ls.ended = m.now()
		}
		stale = ls.partials
	}
	m.mu.Unlock()
	if len(stale) > 0 {
		slog.Info("Discarding the output of an attempt that's no longer wanted", "task", ls.task.label, "worker", id.Name, "files", len(stale))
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
	t := ls.task
	if wk := m.workers[id.Name]; wk != nil {
		wk.Failed++
	}
	slog.Warn("Task failed", "task", t.label, "worker", id.Name, "class", f.Class, "err", f.Message)
	switch {
	case t.cancelled:
		// RunTask has already returned.
	case f.Class == api.FailLost:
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
			slog.Warn("Lease expired; requeueing the task", "task", ls.task.label, "worker", ls.worker, "lease", id)
			ls.current, ls.ended = false, now
			if !ls.task.cancelled {
				m.requeueLocked(ls.task)
			}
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
	return api.Running{Lease: ls.id, Label: ls.task.label, Worker: ls.worker, Started: ls.started, Progress: ls.progress}
}

// Queued is how many tasks are waiting for a worker.
func (m *Master) Queued() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queue)
}
