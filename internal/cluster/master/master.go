// Package master is the cluster's master: the API workers and clients
// call over mutual TLS, and the read-only status page. It hands tasks
// to workers as leases: RunTask queues one and waits for its result,
// and Runner turns ffmpeg commands into tasks.
package master

import (
	"context"
	"crypto"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
	"github.com/scottlaird/videoencoder/internal/config"
)

// Master serves the API.
type Master struct {
	CA       *pki.CA
	Registry *pki.Registry
	Server   *pki.Keypair // the master's own certificate and key
	// Version is this build's version, shown on the status page.
	Version string
	// Paths maps logical roots to this host's mount points, for the
	// paths in tasks.
	Paths config.Paths
	// Exec runs goals, and Check, if set, vets a goal before it's
	// accepted.
	Exec  GoalExec
	Check func(api.GoalRequest) error

	// AdoptGrace is how long after starting the master hands out no new
	// work, so workers still running tasks from before a restart can
	// reconnect and have them adopted rather than duplicated.
	AdoptGrace time.Duration

	// now, poll, ttl, adoptWait and stallAfter are replaced in tests.
	now       func() time.Time
	poll      time.Duration // how long a lease request is held open
	ttl       time.Duration // how long a lease lasts without a heartbeat
	adoptWait time.Duration // how long an orphan lease waits to be claimed
	// stallAfter is how long a task may go without getting further
	// before it counts as stalled.
	stallAfter time.Duration
	leaseFrom  time.Time // no new leases before this

	// learned is what finished tasks taught the master, kept in
	// learnedPath if set.
	learned     learned
	learnedPath string
	// settings are workers' saved settings, kept in settingsPath.
	settings     map[string]workerSettings
	settingsPath string

	mu      sync.Mutex
	workers map[string]*workerState
	queue   []*task
	leases  map[string]*leaseState
	kick    chan struct{} // closed when the queue changes

	gmu     sync.Mutex
	goals   map[string]*goalRun
	goalDir string
	goalCtx context.Context
	// releaseLock gives up master.lock.
	releaseLock func()
}

type workerState struct {
	api.Worker
	instance string // from its last hello; see api.Hello
	polling  int    // lease requests outstanding
	// pending is the open lease request, if any, updated as the
	// worker's tasks end and free what they used.
	pending *api.LeaseRequest
	// paused and draining keep it from new work; see controlWorker.
	paused, draining bool
	// quarantined are devices it last said it had taken out of use.
	quarantined []api.Device
}

// connected reports whether w has talked to the master recently.
func (w *workerState) connected(now time.Time) bool {
	return w.polling > 0 || now.Sub(w.LastSeen) < connectedWithin
}

// connectedWithin is how recently a worker must have talked to the
// master to count as connected. It's longer than a lease poll.
const connectedWithin = api.LeasePoll + 15*time.Second

// New makes a master.
func New(ca *pki.CA, registry *pki.Registry, server *pki.Keypair, version string) *Master {
	return &Master{CA: ca, Registry: registry, Server: server, Version: version, now: time.Now, poll: api.LeasePoll, ttl: api.LeaseTTL, adoptWait: adoptWait, stallAfter: api.StallAfter,
		workers: map[string]*workerState{}, leases: map[string]*leaseState{}, kick: make(chan struct{}),
		goals: map[string]*goalRun{}}
}

// TLSConfig is the API listener's TLS config.
func (m *Master) TLSConfig() *tls.Config {
	return pki.ServerConfig(m.Server, m.CA.Cert, m.Registry, pki.RoleWorker, pki.RoleClient)
}

// Handler is the API.
func (m *Master) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST "+api.PathHello, m.role(pki.RoleWorker, m.hello))
	mux.Handle("POST "+api.PathLease, m.role(pki.RoleWorker, m.lease))
	mux.Handle("POST "+api.PathLeases+"{id}/heartbeat", m.role(pki.RoleWorker, m.heartbeat))
	mux.Handle("POST "+api.PathLeases+"{id}/complete", m.role(pki.RoleWorker, m.complete))
	mux.Handle("POST "+api.PathLeases+"{id}/fail", m.role(pki.RoleWorker, m.fail))
	mux.Handle("POST "+api.PathRenew, m.role("", m.renew))
	mux.Handle("GET "+api.PathWorkers, m.role(pki.RoleClient, m.listWorkers))
	mux.Handle("POST "+api.PathWorkers+"/{name}/{action}", m.role(pki.RoleClient, m.controlWorker))
	mux.Handle("POST "+api.PathWorkers+"/{name}/cost", m.role(pki.RoleClient, m.setCost))
	mux.Handle("POST "+api.PathWorkers+"/{name}/bounce", m.role(pki.RoleClient, m.bounceWorker))
	mux.Handle("POST "+api.PathTasks+"{lease}/bounce", m.role(pki.RoleClient, m.bounceTask))
	mux.Handle("POST "+api.PathGoals, m.role(pki.RoleClient, m.submitGoal))
	mux.Handle("GET "+api.PathGoals, m.role(pki.RoleClient, m.listGoals))
	mux.Handle("GET "+api.PathGoals+"/{id}", m.role(pki.RoleClient, m.getGoal))
	mux.Handle("GET "+api.PathGoals+"/{id}/events", m.role(pki.RoleClient, m.goalEvents))
	mux.Handle("POST "+api.PathGoals+"/{id}/cancel", m.role(pki.RoleClient, m.cancelGoal))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		api.WriteError(w, api.Errorf(http.StatusNotFound, "not_found", "no such endpoint: %s %s", r.Method, r.URL.Path))
	})
	return mux
}

// handler is an API handler that knows who's calling.
type handler func(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error

// role checks the protocol version and that the caller has role (any
// member, if role is ""), then runs h.
func (m *Master) role(role string, h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get(api.ProtocolHeader); v != api.Protocol {
			api.WriteError(w, api.Errorf(http.StatusUpgradeRequired, "protocol",
				"this master speaks protocol %s, the request %q; update videoencoder so they match", api.Protocol, v))
			return
		}
		id, _, err := pki.PeerIdentity(r.TLS)
		if err != nil {
			api.WriteError(w, api.Errorf(http.StatusUnauthorized, "no_certificate", "%v", err))
			return
		}
		if role != "" && id.Role != role {
			api.WriteError(w, api.Errorf(http.StatusForbidden, "wrong_role", "%s needs a %s certificate, not %s", r.URL.Path, role, id))
			return
		}
		if e := h(w, r, id); e != nil {
			slog.Info("API request refused", "peer", id.String(), "path", r.URL.Path, "status", e.Status, "err", e.Message)
			api.WriteError(w, e)
		}
	})
}

func decode(r *http.Request, v any) *api.Error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return api.Errorf(http.StatusBadRequest, "bad_request", "decoding body: %v", err)
	}
	return nil
}

func (m *Master) hello(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	var h api.Hello
	if e := decode(r, &h); e != nil {
		return e
	}
	now := m.now()
	m.mu.Lock()
	wk := m.workers[id.Name]
	if wk == nil {
		wk = &workerState{Worker: api.Worker{Name: id.Name, State: "ready"}}
		m.workers[id.Name] = wk
	}
	wk.Version, wk.Facts, wk.Roots, wk.Caps = h.Version, h.Facts, orEmpty(h.Roots), h.Caps
	saved := m.settings[id.Name]
	// A cost set without --save, and a drain, last until the worker
	// restarts, as in the reboot it was drained for. It also says hello
	// without restarting: when it lost the master for a moment, or when
	// its encoders, devices or roots change.
	if h.Instance == "" || h.Instance != wk.instance {
		wk.Cost = h.Cost
		if wk.Cost <= 0 {
			wk.Cost = 1
		}
		if saved.Cost > 0 {
			wk.Cost = saved.Cost
		}
		wk.draining = false
	}
	wk.instance = h.Instance
	wk.paused = saved.Paused
	wk.quarantined = nil
	wk.Since, wk.LastSeen = now, now
	reply := api.HelloReply{Adopt: []string{}, Kill: []string{}, Heartbeat: int(api.HeartbeatEvery / time.Second)}
	m.helloLeasesLocked(id.Name, h.Leases, &reply)
	m.kickLocked()
	m.mu.Unlock()
	slog.Info("Worker said hello", "worker", id.Name, "version", h.Version, "roots", h.Roots, "leases", len(h.Leases))
	api.WriteJSON(w, http.StatusOK, reply)
	return nil
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// lease hands the worker the first queued task it can run, waiting up
// to api.LeasePoll for one before answering 204. Held open, it also
// tells the master the worker is alive.
func (m *Master) lease(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	var req api.LeaseRequest
	if e := decode(r, &req); e != nil {
		return e
	}
	m.mu.Lock()
	wk := m.workers[id.Name]
	if wk == nil {
		m.mu.Unlock()
		return api.Errorf(http.StatusConflict, "hello_first", "say hello before asking for work")
	}
	wk.LastSeen = m.now()
	wk.polling++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		wk.polling--
		wk.LastSeen = m.now()
		m.mu.Unlock()
	}()
	t := time.NewTimer(m.poll)
	defer t.Stop()
	m.mu.Lock()
	wk.pending = &req
	wk.quarantined = req.Quarantined
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if wk.pending == &req {
			wk.pending = nil
		}
		m.mu.Unlock()
	}()
	for {
		m.mu.Lock()
		var l *api.Lease
		var graceOver <-chan time.Time
		if wait := m.leaseFrom.Sub(m.now()); wait > 0 {
			graceOver = time.After(wait)
		} else {
			l = m.nextLocked(wk, req)
		}
		kick := m.kick
		m.mu.Unlock()
		if l != nil {
			api.WriteJSON(w, http.StatusOK, l)
			return nil
		}
		select {
		case <-kick:
			continue
		case <-graceOver:
			continue
		case <-t.C:
		case <-r.Context().Done():
		}
		break
	}
	w.Header().Set(api.ProtocolHeader, api.Protocol)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// renew signs a new certificate for the caller's identity, as its
// current certificate names it, whatever the request says.
func (m *Master) renew(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	var req api.RenewRequest
	if e := decode(r, &req); e != nil {
		return e
	}
	csr, err := pki.ParseRequest([]byte(req.Request))
	if err != nil {
		return api.Errorf(http.StatusBadRequest, "bad_request", "%v", err)
	}
	var facts map[string]string
	for _, rec := range m.Registry.Records() {
		if rec.Role == id.Role && rec.Name == id.Name {
			facts = rec.Facts
		}
	}
	cert, err := m.CA.Sign(pki.Issue{ID: id, Public: csr.PublicKey}, m.now())
	if err != nil {
		return api.Errorf(http.StatusBadRequest, "bad_request", "%v", err)
	}
	if err := m.Registry.Add(cert, facts); err != nil {
		return api.Errorf(http.StatusInternalServerError, "registry", "%v", err)
	}
	slog.Info("Renewed a certificate", "peer", id.String(), "serial", pki.SerialText(cert), "until", cert.NotAfter)
	api.WriteJSON(w, http.StatusOK, api.RenewReply{Cert: string(pki.EncodeCert(cert))})
	return nil
}

func (m *Master) listWorkers(w http.ResponseWriter, r *http.Request, id pki.Identity) *api.Error {
	api.WriteJSON(w, http.StatusOK, m.Workers())
	return nil
}

// Workers is every worker that has said hello since the master
// started, by name.
func (m *Master) Workers() []api.Worker {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.Worker
	for _, name := range slices.Sorted(maps.Keys(m.workers)) {
		out = append(out, m.workerLocked(m.workers[name]))
	}
	return out
}

// workerLocked is wk as clients see it.
func (m *Master) workerLocked(wk *workerState) api.Worker {
	w := wk.Worker
	w.Connected = wk.connected(m.now())
	w.State = m.stateLocked(wk)
	w.Tasks = []api.Running{}
	w.InUse = api.Resources{}
	for _, ls := range m.currentLeasesLocked(wk.Name) {
		w.Tasks = append(w.Tasks, ls.running())
		if ls.task != nil {
			w.InUse = w.InUse.Add(ls.task.spec.Needs.Resources)
		}
	}
	slices.SortFunc(w.Tasks, func(a, b api.Running) int { return a.Started.Compare(b.Started) })
	w.Speeds = maps.Clone(m.learned.Speeds[wk.Name])
	w.Quarantined = wk.quarantined
	return w
}

// RenewOwn re-issues the master's server certificate, for the same
// addresses, when it's two thirds through its life. It's called at
// startup and then daily.
func (m *Master) RenewOwn(keyPath, certPath string) error {
	leaf, err := m.Server.Leaf()
	if err != nil {
		return err
	}
	if !pki.RenewDue(leaf, m.now()) {
		return nil
	}
	c, err := m.Server.Certificate()
	if err != nil {
		return err
	}
	signer, ok := c.PrivateKey.(crypto.Signer)
	if !ok {
		return errors.New("master key has no public key")
	}
	cert, err := m.CA.Sign(pki.Issue{ID: pki.Identity{Role: pki.RoleMaster}, Public: signer.Public(), DNS: leaf.DNSNames, IPs: leaf.IPAddresses}, m.now())
	if err != nil {
		return err
	}
	if err := m.Registry.Add(cert, nil); err != nil {
		return err
	}
	if err := pki.WriteFile(certPath, pki.EncodeCert(cert), 0o644); err != nil {
		return err
	}
	slog.Info("Renewed the master's certificate", "until", cert.NotAfter)
	return nil
}

// Serve runs the API on ln until ctx is done.
func (m *Master) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           m.Handler(),
		TLSConfig:         m.TLSConfig(),
		ReadHeaderTimeout: 10 * time.Second,
		// Refused handshakes (a revoked worker, a stranger) are worth
		// seeing in the log.
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelInfo),
	}
	m.mu.Lock()
	m.leaseFrom = m.now().Add(m.AdoptGrace)
	m.mu.Unlock()
	go m.expireLoop(ctx)
	return serve(ctx, srv, tls.NewListener(ln, srv.TLSConfig))
}

func serve(ctx context.Context, srv *http.Server, ln net.Listener) error {
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shut)
		if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// Listen opens addr, explaining a busy port.
func Listen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listening on %s: %w", addr, err)
	}
	return ln, nil
}
