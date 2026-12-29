package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
)

// workerSettings are what clients set on a worker that outlast the
// master: a saved cost, and being paused.
type workerSettings struct {
	Cost   float64 `json:"cost,omitempty"` // 0: worker.yaml's
	Paused bool    `json:"paused,omitempty"`
}

// SettingsFile is where the master keeps workers' saved settings, in
// its goal directory.
const SettingsFile = "workers.json"

// LoadSettings reads workers' saved settings from path, and saves to
// it from now on.
func (m *Master) LoadSettings(path string) error {
	s := map[string]workerSettings{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(data, &s); err != nil {
			return fmt.Errorf("reading %s: %w", path, err)
		}
	}
	m.mu.Lock()
	m.settings, m.settingsPath = s, path
	m.mu.Unlock()
	return nil
}

func (m *Master) saveSettingsLocked() error {
	if m.settingsPath == "" {
		return nil
	}
	data, err := json.MarshalIndent(m.settings, "", "  ")
	if err != nil {
		return err
	}
	return pki.WriteFile(m.settingsPath, append(data, '\n'), 0o644)
}

// availableLocked reports whether w takes new work: connected, and not
// paused, draining, or running a stalled task.
func (m *Master) availableLocked(w *workerState, now time.Time) bool {
	return w.connected(now) && !w.paused && !w.draining && !m.stalledLocked(w.Name)
}

// stateLocked is w's state as clients see it.
func (m *Master) stateLocked(w *workerState) string {
	switch {
	case w.paused:
		return api.WorkerPaused
	case w.draining && len(m.currentLeasesLocked(w.Name)) > 0:
		return api.WorkerDraining
	case w.draining:
		return api.WorkerDrained
	case m.stalledLocked(w.Name):
		return api.WorkerStalled
	}
	return api.WorkerReady
}

func (m *Master) currentLeasesLocked(worker string) []*leaseState {
	var out []*leaseState
	for _, ls := range m.leases {
		if ls.current && ls.worker == worker {
			out = append(out, ls)
		}
	}
	return out
}

// workerFor finds the worker a client request names.
func (m *Master) workerForLocked(r *http.Request) (*workerState, *api.Error) {
	wk := m.workers[r.PathValue("name")]
	if wk == nil {
		return nil, api.Errorf(http.StatusNotFound, "no_worker", "no worker %q has connected since the master started", r.PathValue("name"))
	}
	return wk, nil
}

// controlWorker handles drain, pause and resume.
func (m *Master) controlWorker(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	m.mu.Lock()
	defer m.mu.Unlock()
	wk, e := m.workerForLocked(r)
	if e != nil {
		return e
	}
	action := r.PathValue("action")
	switch action {
	case "drain":
		wk.draining = true
	case "pause":
		wk.paused = true
	case "resume":
		wk.paused, wk.draining = false, false
	default:
		return api.Errorf(http.StatusNotFound, "no_action", "workers can be drained, paused or resumed, not %q", action)
	}
	s := m.settings[wk.Name]
	s.Paused = wk.paused
	m.setSettingsLocked(wk.Name, s)
	if err := m.saveSettingsLocked(); err != nil {
		slog.Warn("Couldn't save workers' settings", "err", err)
	}
	m.kickLocked()
	slog.Info("Worker "+action, "worker", wk.Name, "by", id.Name)
	api.WriteJSON(w, http.StatusOK, m.workerLocked(wk))
	return nil
}

func (m *Master) setSettingsLocked(name string, s workerSettings) {
	if m.settings == nil {
		m.settings = map[string]workerSettings{}
	}
	if s == (workerSettings{}) {
		delete(m.settings, name)
	} else {
		m.settings[name] = s
	}
}

// setCost changes a worker's cost for work not yet leased, until it
// says hello again, or for good with save.
func (m *Master) setCost(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	var req api.CostRequest
	if e := decode(r, &req); e != nil {
		return e
	}
	if req.Cost <= 0 {
		return api.Errorf(http.StatusBadRequest, "bad_request", "a cost must be more than 0")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	wk, e := m.workerForLocked(r)
	if e != nil {
		return e
	}
	wk.Cost = req.Cost
	if req.Save {
		s := m.settings[wk.Name]
		s.Cost = req.Cost
		m.setSettingsLocked(wk.Name, s)
		if err := m.saveSettingsLocked(); err != nil {
			return api.Errorf(http.StatusInternalServerError, "save_failed", "the cost is set, but saving it failed: %v", err)
		}
	}
	m.kickLocked()
	slog.Info("Worker cost changed", "worker", wk.Name, "cost", req.Cost, "saved", req.Save, "by", id.Name)
	api.WriteJSON(w, http.StatusOK, m.workerLocked(wk))
	return nil
}

// bounceWorker bounces every task a worker is running.
func (m *Master) bounceWorker(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	m.mu.Lock()
	defer m.mu.Unlock()
	wk, e := m.workerForLocked(r)
	if e != nil {
		return e
	}
	var bounced []string
	for _, ls := range m.currentLeasesLocked(wk.Name) {
		m.bounceLocked(ls, id.Name)
		bounced = append(bounced, ls.id)
	}
	slices.Sort(bounced)
	api.WriteJSON(w, http.StatusOK, api.BounceReply{Bounced: orEmpty(bounced)})
	return nil
}

// bounceTask bounces one lease.
func (m *Master) bounceTask(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ls := m.leases[r.PathValue("lease")]
	if ls == nil || !ls.current {
		return api.Errorf(http.StatusNotFound, "no_lease", "no running task has lease %q", r.PathValue("lease"))
	}
	m.bounceLocked(ls, id.Name)
	api.WriteJSON(w, http.StatusOK, api.BounceReply{Bounced: []string{ls.id}})
	return nil
}

// bounceLocked revokes a lease. The master forgets it at once: its
// task goes back in the queue without counting as a failure, kept off
// that worker unless no other can run it, and the worker hears the
// lease is lost at its next heartbeat, within 5 seconds, so it stops
// ffmpeg and removes its partial. Work done so far is lost.
func (m *Master) bounceLocked(ls *leaseState, by string) {
	slog.Info("Bouncing a task", "task", ls.label, "worker", ls.worker, "lease", ls.id, "by", by)
	ls.current, ls.ended = false, m.now()
	m.releasedLocked(ls)
	if t := ls.task; t != nil && t.lease == ls && !t.cancelled {
		t.exclude[ls.worker] = true
		m.requeueLocked(t)
	}
}
