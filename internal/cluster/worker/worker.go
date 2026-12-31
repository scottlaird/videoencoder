// Package worker is a cluster worker: it dials the master, says hello,
// and keeps a lease request outstanding while it has room for work.
// Workers never listen; everything they do starts with a request to
// the master. A worker runs one leased task at a time, heartbeating
// it, and keeps its certificate renewed.
package worker

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
	"github.com/scottlaird/videoencoder/internal/config"
)

// Worker is one worker's connection to the master.
type Worker struct {
	Client  *api.Client
	Own     *pki.Keypair // to renew, and to know its name
	Version string
	Facts   map[string]string
	Cost    float64
	// Paths maps logical roots to this host's mount points. The roots
	// whose directories are Reachable are the trees it gets tasks for,
	// checked every RootsEvery (default a minute).
	Paths      config.Paths
	RootsEvery time.Duration
	// Tools maps a task's tool, such as "ffmpeg", to the binary to run.
	Tools map[string]string
	// Caps are its encoders, devices and budget. A zero budget means
	// this host's CPUs and most of its memory; no encoders means it
	// accepts any task.
	Caps api.Caps
	// Exec runs a task's command; nil runs it as a subprocess.
	Exec ExecFunc
	// HeartbeatEvery is how often to heartbeat a running task; default
	// api.HeartbeatEvery.
	HeartbeatEvery time.Duration

	// RenewEvery is how often to check whether the certificate is due
	// for renewal; default an hour.
	RenewEvery time.Duration
	// Backoff is how long to wait between failed attempts.
	Backoff api.Backoff
	// MasterWait is how long a running task carries on without the
	// master; default api.MasterWait.
	MasterWait time.Duration
	// QuarantineFor is how long a device that fails stays out of use;
	// default DeviceQuarantine.
	QuarantineFor time.Duration
	// ScratchDir is where each attempt that asks for one gets its
	// private scratch directory (see api.Scratch); "" is the system's
	// temporary directory.
	ScratchDir string
	// Recheck, if set, detects the worker's encoders and devices again,
	// every RecheckEvery (default an hour) while it's idle. A change is
	// reported to the master with a new hello.
	Recheck      func(ctx context.Context) ([]string, []api.Device, error)
	RecheckEvery time.Duration

	instance string // random, made by Run; see api.Hello

	mu      sync.Mutex
	held    map[string]*held // leases running, or reporting their result
	offered *[]string        // the roots last offered in a hello; nil before one
	rehello chan struct{}    // asks the session to say hello again
	changed chan struct{}    // closed when a lease starts or ends

	capsMu     sync.Mutex
	capsFilled *api.Caps // Caps with the budget filled in; nil until needed
	// quarantine holds devices out of use until a time, by kind and
	// path.
	quarantine map[api.Device]time.Time
}

// errRehello ends a session so the next starts at once with a hello:
// the master has forgotten this worker, as after a restart.
var errRehello = errors.New("the master doesn't know this worker; saying hello again")

// askRehello asks the session to say hello again, if it isn't already.
func (w *Worker) askRehello() {
	select {
	case w.rehello <- struct{}{}:
	default:
	}
}

// Run talks to the master until ctx is done. It returns only for
// ctx, or for an error retrying can't fix, such as a revoked
// certificate.
func (w *Worker) Run(ctx context.Context) error {
	if w.Backoff.Min == 0 {
		w.Backoff = api.Backoff{Min: time.Second, Max: 30 * time.Second}
	}
	w.instance = rand.Text()
	w.mu.Lock()
	w.held = map[string]*held{}
	w.rehello = make(chan struct{}, 1)
	w.changed = make(chan struct{})
	w.mu.Unlock()
	go w.renewLoop(ctx)
	go w.recheckLoop(ctx)
	go w.rootsLoop(ctx)
	defer w.waitHeld()
	for ctx.Err() == nil {
		err := w.session(ctx)
		if ctx.Err() != nil {
			break
		}
		if errors.Is(err, errRehello) {
			slog.Info("The master doesn't know this worker, as after a restart; saying hello again")
			continue
		}
		if !api.Retryable(err) {
			var e *api.Error
			if errors.As(err, &e) && (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden) {
				return fmt.Errorf("the master refused this worker: %w", err)
			}
			if errors.As(err, &e) && e.Status == http.StatusUpgradeRequired {
				return err
			}
		}
		d := w.Backoff.Next()
		if strings.Contains(err.Error(), "tls: bad certificate") {
			slog.Warn("The master refused this worker's certificate: it may have been revoked; re-enroll it from the master if so", "in", d.Round(time.Millisecond))
		} else {
			slog.Warn("Lost the master; retrying", "err", err, "in", d.Round(time.Millisecond))
		}
		if api.Sleep(ctx, d) != nil {
			break
		}
	}
	return ctx.Err()
}

// session says hello, listing the leases still running so a restarted
// master can adopt them, and then asks for work whenever it has room,
// until something fails.
func (w *Worker) session(ctx context.Context) error {
	// This hello answers any asked for before it's built. One asked for
	// later, even before the reply, may be about something it doesn't
	// say, so that request stays for another hello.
	select {
	case <-w.rehello:
	default:
	}
	var reply api.HelloReply
	hello := api.Hello{Instance: w.instance, Version: w.Version, Facts: w.Facts, Leases: w.heldLeases(), Cost: w.Cost, Roots: w.roots(), Caps: w.caps()}
	if _, err := w.Client.Do(ctx, http.MethodPost, api.PathHello, hello, &reply); err != nil {
		return err
	}
	slog.Info("Connected to the master", "master", w.Client.Base.String(), "adopted", len(reply.Adopt), "killed", len(reply.Kill))
	w.Backoff.Reset()
	for _, id := range reply.Kill {
		w.mu.Lock()
		h := w.held[id]
		w.mu.Unlock()
		if h != nil {
			slog.Info("The master doesn't want a task this worker is still running; stopping it", "lease", id, "task", h.lease.Label)
			h.stop(api.HeartbeatLost)
		}
	}
	for {
		free, idle, quarantined := w.free()
		if !idle && free.Threads+api.ThreadSlack*w.caps().Budget.Threads < 1 {
			// Full, slack and all: wait for a task to end.
			select {
			case <-w.changedChan():
			case <-w.rehello:
				return errRehello
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		// Ask for work. The request stays open even if a task ends
		// meanwhile: the master hears of that and counts what it frees.
		// Cancelling instead could lose a lease the master had just
		// sent. Only a hello cuts it short.
		pollCtx, cancelPoll := context.WithCancel(ctx)
		rehello := false
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			select {
			case <-w.rehello:
				rehello = true
				cancelPoll()
			case <-pollCtx.Done():
			}
		}()
		var l api.Lease
		got, err := w.Client.Do(pollCtx, http.MethodPost, api.PathLease, api.LeaseRequest{Free: free, Idle: idle, Quarantined: quarantined}, &l)
		cancelPoll()
		<-watchDone
		var e *api.Error
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case rehello, errors.As(err, &e) && e.Status == http.StatusConflict:
			return errRehello
		case err != nil:
			return err
		case got:
			w.start(ctx, l)
		}
	}
}

// running is a lease that's running or reporting, if any.
func (w *Worker) running() *held {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, h := range w.held {
		return h
	}
	return nil
}

// heldLeases lists the leases running or reporting, for hello.
func (w *Worker) heldLeases() []api.HeldLease {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := []api.HeldLease{}
	for _, h := range w.held {
		out = append(out, api.HeldLease{ID: h.lease.ID, Key: h.lease.Key, Label: h.lease.Label, Partials: h.lease.Task.Partials, Started: h.started})
	}
	return out
}

// waitHeld waits for running leases to stop, at shutdown.
func (w *Worker) waitHeld() {
	for {
		h := w.running()
		if h == nil {
			return
		}
		<-h.done
	}
}

func (w *Worker) renewLoop(ctx context.Context) {
	every := w.RenewEvery
	if every == 0 {
		every = time.Hour
	}
	for {
		if err := Renew(ctx, w.Client, w.Own, time.Now()); err != nil {
			slog.Warn("Couldn't renew the certificate", "err", err)
		}
		if api.Sleep(ctx, every) != nil {
			return
		}
	}
}

// Renew asks the master for a new certificate for own's key if the
// current one is two thirds through its life, and saves it, which own
// then picks up. It's for workers and clients alike.
func Renew(ctx context.Context, c *api.Client, own *pki.Keypair, now time.Time) error {
	leaf, err := own.Leaf()
	if err != nil {
		return err
	}
	if !pki.RenewDue(leaf, now) {
		return nil
	}
	data, err := os.ReadFile(own.KeyPath)
	if err != nil {
		return err
	}
	key, err := pki.ParseKey(data)
	if err != nil {
		return err
	}
	req, err := pki.NewRequest(key, "renewal")
	if err != nil {
		return err
	}
	var reply api.RenewReply
	if _, err := c.Do(ctx, http.MethodPost, api.PathRenew, api.RenewRequest{Request: string(req)}, &reply); err != nil {
		return err
	}
	cert, err := pki.ParseCert([]byte(reply.Cert))
	if err != nil {
		return err
	}
	if !key.PublicKey().Equal(cert.PublicKey) {
		return errors.New("the renewed certificate is for a different key")
	}
	if err := pki.WriteFile(own.CertPath, pki.EncodeCert(cert), 0o644); err != nil {
		return err
	}
	slog.Info("Renewed the certificate", "until", cert.NotAfter, "path", filepath.Base(own.CertPath))
	return nil
}
