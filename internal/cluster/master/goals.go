package master

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
	"github.com/scottlaird/videoencoder/internal/progress"
)

// GoalExec does a goal's work, reporting progress through ctx as a
// local run does. It's videoencoder's own render and publish, with a
// Runner that sends ffmpeg to workers.
type GoalExec func(ctx context.Context, g api.Goal) error

// keepGoals is how long a finished goal is kept for status.
const keepGoals = 7 * 24 * time.Hour

// goalRun is a goal the master knows, running or finished.
type goalRun struct {
	mu        sync.Mutex
	goal      api.Goal
	tracker   progress.Tracker
	history   []api.Event          // every event but most TaskUpdated; see Report
	latest    map[string]api.Event // the last TaskUpdated per video and task
	subs      map[chan api.Event]bool
	cancel    context.CancelFunc
	cancelled bool          // by a client
	done      chan struct{} // closed when it stops running
	// stopping is the master's context: once it ends, the goal's work
	// fails only because the master is stopping, which isn't news.
	stopping context.Context
}

// Report records e, and sends it to anyone watching. Of a task's
// updates it keeps the last, and those where it moved to or from a
// worker, stalled or recovered, so a watcher who joins later can tell
// when they happened.
func (r *goalRun) Report(e progress.Event) {
	if r.stopping != nil && r.stopping.Err() != nil {
		return
	}
	r.tracker.Apply(e)
	ae := api.EventOf(e)
	r.mu.Lock()
	defer r.mu.Unlock()
	if e.Kind == progress.TaskUpdated {
		key := e.Video + "\x00" + e.Task
		if was := r.latest[key].State; was.Worker != ae.State.Worker || was.Stalled != ae.State.Stalled {
			r.history = append(r.history, ae)
		}
		r.latest[key] = ae
	} else {
		r.history = append(r.history, ae)
	}
	for ch := range r.subs {
		select {
		case ch <- ae:
		default:
			// A watcher that can't keep up is dropped; it reconnects
			// and replays.
			delete(r.subs, ch)
			close(ch)
		}
	}
}

func (r *goalRun) summary() api.GoalSummary {
	r.mu.Lock()
	g := r.goal
	r.mu.Unlock()
	vs := r.tracker.Snapshot()
	s := api.GoalSummary{Goal: g}
	s.Finished, s.Total = progress.Counts(vs)
	var current []string
	for _, v := range vs {
		if v.Status == progress.Running && !v.Waiting() {
			current = append(current, v.Name)
		}
	}
	if len(current) > 0 {
		s.Current = current[0]
	}
	if n := len(current) - 1; n > 0 {
		s.Current += fmt.Sprintf(" and %d more", n)
	}
	return s
}

// LoadGoals takes the goal directory's master.lock, reads the goals in
// it, and resumes the live ones. Finished goals older than a week are
// deleted. It returns once they're loaded; goals run until ctx ends.
func (m *Master) LoadGoals(ctx context.Context, dir string, takeOver bool) error {
	if m.Exec == nil {
		return errors.New("no goal executor")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	release, err := takeLock(ctx, filepath.Join(dir, "master.lock"), takeOver)
	if err != nil {
		return err
	}
	m.releaseLock = release
	m.goalDir, m.goalCtx = dir, ctx
	paths, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return err
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var g api.Goal
		if err := yaml.Unmarshal(data, &g); err != nil || g.ID == "" {
			slog.Warn("Skipping an unreadable goal file", "path", p, "err", err)
			continue
		}
		if g.State != api.GoalLive && m.now().Sub(g.Ended) > keepGoals {
			os.Remove(p)
			continue
		}
		r := m.addGoal(g)
		if g.State == api.GoalLive {
			slog.Info("Resuming a goal", "goal", g.ID, "targets", g.Targets)
			m.startGoal(r)
		}
	}
	return nil
}

// lockStale is how old master.lock must be before another master may
// take over without --take-over.
const lockStale = 60 * time.Second

// takeLock claims the goal directory for this process, and keeps the
// claim fresh until ctx ends or release is called, either of which
// removes it. NFS locking isn't trusted, so the lock is a lease: a file
// rewritten every 10 s, stale after a minute.
func takeLock(ctx context.Context, path string, takeOver bool) (release func(), err error) {
	host, _ := os.Hostname()
	me := fmt.Sprintf("%s %d %s", host, os.Getpid(), newLeaseID())
	holder := func() string {
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
	}
	if h := holder(); h != "" && h != me && !takeOver {
		if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) < lockStale {
			return nil, fmt.Errorf("another master (%s) holds %s; if it's down, wait a minute or use --take-over", h, path)
		}
	}
	write := func() error {
		return pki.WriteFile(path, []byte(me+"\n"+time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
	}
	if err := write(); err != nil {
		return nil, err
	}
	stop := make(chan struct{})
	var once sync.Once
	release = func() {
		once.Do(func() {
			close(stop)
			if holder() == me {
				os.Remove(path)
			}
		})
	}
	context.AfterFunc(ctx, release)
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if h := holder(); h != me {
					slog.Error("Another master took over the goal directory", "path", path, "holder", h)
					continue
				}
				if err := write(); err != nil {
					slog.Warn("Couldn't refresh master.lock", "err", err)
				}
			}
		}
	}()
	return release, nil
}

// ReleaseGoals gives up the goal directory's lock, at shutdown. Live
// goals stay live, for whichever master starts next.
func (m *Master) ReleaseGoals() {
	if m.releaseLock != nil {
		m.releaseLock()
	}
}

func (m *Master) addGoal(g api.Goal) *goalRun {
	r := &goalRun{goal: g, latest: map[string]api.Event{}, subs: map[chan api.Event]bool{}, done: make(chan struct{}), stopping: m.goalCtx}
	if g.State != api.GoalLive {
		close(r.done)
	}
	m.gmu.Lock()
	m.goals[g.ID] = r
	m.gmu.Unlock()
	return r
}

func (m *Master) saveGoal(g api.Goal) error {
	data, err := yaml.Marshal(g)
	if err != nil {
		return err
	}
	return pki.WriteFile(filepath.Join(m.goalDir, g.ID+".yaml"), data, 0o644)
}

// startGoal runs r's goal until it ends or the master stops.
func (m *Master) startGoal(r *goalRun) {
	ctx, cancel := context.WithCancel(m.goalCtx)
	r.mu.Lock()
	r.cancel = cancel
	g := r.goal
	r.mu.Unlock()
	go func() {
		defer cancel()
		err := m.Exec(progress.WithReporter(ctx, r), g)
		r.mu.Lock()
		if m.goalCtx.Err() != nil && !r.cancelled {
			// The master is stopping: the goal stays live, and resumes
			// when it starts again.
			r.mu.Unlock()
			return
		}
		r.goal.Ended = m.now()
		switch {
		case r.cancelled:
			r.goal.State = api.GoalCancelled
		case err != nil:
			r.goal.State, r.goal.Error = api.GoalFailed, err.Error()
		default:
			r.goal.State = api.GoalDone
		}
		g := r.goal
		r.mu.Unlock()
		// Saved before anyone is told, so whoever hears it has ended
		// finds it so on disk.
		if err := m.saveGoal(g); err != nil {
			slog.Error("Couldn't save a goal", "goal", g.ID, "err", err)
		}
		slog.Info("Goal ended", "goal", g.ID, "state", g.State, "err", g.Error)
		final := api.Event{Kind: progress.VideoDone, Time: g.Ended, Goal: &g}
		r.mu.Lock()
		for ch := range r.subs {
			select {
			case ch <- final:
			default: // a watcher this far behind reconnects and replays
			}
			close(ch)
		}
		r.subs = map[chan api.Event]bool{}
		close(r.done)
		r.mu.Unlock()
	}()
}

func newGoalID(now time.Time) string {
	b := make([]byte, 2)
	rand.Read(b)
	return now.Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

func (m *Master) submitGoal(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	if m.goalDir == "" {
		return api.Errorf(http.StatusServiceUnavailable, "no_goals", "this master isn't running goals")
	}
	var req api.GoalRequest
	if e := decode(r, &req); e != nil {
		return e
	}
	if len(req.Targets) == 0 {
		return api.Errorf(http.StatusBadRequest, "bad_request", "no targets")
	}
	if m.Check != nil {
		if err := m.Check(req); err != nil {
			return api.Errorf(http.StatusBadRequest, "bad_goal", "%v", err)
		}
	}
	now := m.now()
	g := api.Goal{ID: newGoalID(now), GoalRequest: req, By: id.String(), Created: now, State: api.GoalLive}
	if err := m.saveGoal(g); err != nil {
		return api.Errorf(http.StatusInternalServerError, "storage", "saving the goal: %v", err)
	}
	slog.Info("Goal submitted", "goal", g.ID, "by", g.By, "targets", g.Targets)
	m.startGoal(m.addGoal(g))
	api.WriteJSON(w, http.StatusCreated, g)
	return nil
}

func (m *Master) goal(r *http.Request) (*goalRun, *api.Error) {
	m.gmu.Lock()
	defer m.gmu.Unlock()
	g := m.goals[r.PathValue("id")]
	if g == nil {
		return nil, api.Errorf(http.StatusNotFound, "no_goal", "no goal %q", r.PathValue("id"))
	}
	return g, nil
}

// Goals is every goal the master knows, newest first.
func (m *Master) Goals() []api.GoalSummary {
	m.gmu.Lock()
	runs := make([]*goalRun, 0, len(m.goals))
	for _, r := range m.goals {
		runs = append(runs, r)
	}
	m.gmu.Unlock()
	out := []api.GoalSummary{}
	for _, r := range runs {
		out = append(out, r.summary())
	}
	slices.SortFunc(out, func(a, b api.GoalSummary) int { return b.Created.Compare(a.Created) })
	return out
}

func (m *Master) listGoals(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	gs := m.Goals()
	if st := r.URL.Query().Get("state"); st != "" {
		gs = slices.DeleteFunc(gs, func(g api.GoalSummary) bool { return g.State != st })
	}
	api.WriteJSON(w, http.StatusOK, gs)
	return nil
}

func (m *Master) getGoal(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	g, e := m.goal(r)
	if e != nil {
		return e
	}
	g.mu.Lock()
	st := api.GoalStatus{Goal: g.goal}
	g.mu.Unlock()
	st.Videos = api.Videos(g.tracker.Snapshot())
	api.WriteJSON(w, http.StatusOK, st)
	return nil
}

func (m *Master) cancelGoal(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	g, e := m.goal(r)
	if e != nil {
		return e
	}
	g.mu.Lock()
	live := g.goal.State == api.GoalLive && g.cancel != nil
	if live {
		g.cancelled = true
		g.cancel()
	}
	g.mu.Unlock()
	if !live {
		return api.Errorf(http.StatusConflict, "not_live", "goal %s has already ended", r.PathValue("id"))
	}
	slog.Info("Goal cancelled", "goal", r.PathValue("id"), "by", id.String())
	select {
	case <-g.done:
	case <-time.After(30 * time.Second):
	case <-r.Context().Done():
	}
	g.mu.Lock()
	out := g.goal
	g.mu.Unlock()
	api.WriteJSON(w, http.StatusOK, out)
	return nil
}

// goalEvents streams a goal's events as server-sent events: everything
// so far, then each new one, then a last event carrying the goal once
// it ends.
func (m *Master) goalEvents(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	g, e := m.goal(r)
	if e != nil {
		return e
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return api.Errorf(http.StatusInternalServerError, "no_streaming", "streaming unsupported")
	}
	g.mu.Lock()
	replay := slices.Clone(g.history)
	for _, ev := range g.latest {
		replay = append(replay, ev)
	}
	var ch chan api.Event
	var final *api.Goal
	if g.goal.State == api.GoalLive {
		ch = make(chan api.Event, 1024)
		g.subs[ch] = true
	} else {
		gg := g.goal
		final = &gg
	}
	g.mu.Unlock()
	defer func() {
		if ch != nil {
			g.mu.Lock()
			if g.subs[ch] {
				delete(g.subs, ch)
				close(ch)
			}
			g.mu.Unlock()
		}
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(api.ProtocolHeader, api.Protocol)
	w.WriteHeader(http.StatusOK)
	send := func(ev api.Event) bool {
		data, err := json.Marshal(ev)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		return true
	}
	for _, ev := range replay {
		if !send(ev) {
			return nil
		}
	}
	if final != nil {
		send(api.Event{Kind: progress.VideoDone, Time: final.Ended, Goal: final})
		flusher.Flush()
		return nil
	}
	flusher.Flush()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			if !send(ev) {
				return nil
			}
			flusher.Flush()
			if ev.Goal != nil {
				return nil
			}
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return nil
			}
			flusher.Flush()
		case <-r.Context().Done():
			return nil
		}
	}
}
