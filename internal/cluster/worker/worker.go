// Package worker is a cluster worker: it dials the master, says hello,
// and keeps a lease request outstanding while it has room for work.
// Workers never listen; everything they do starts with a request to
// the master. So far the master has no work to hand out, so a worker
// only stays connected and keeps its certificate renewed.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
)

// Worker is one worker's connection to the master.
type Worker struct {
	Client  *api.Client
	Own     *pki.Keypair // to renew, and to know its name
	Version string
	Facts   map[string]string
	Cost    float64

	// RenewEvery is how often to check whether the certificate is due
	// for renewal; default an hour.
	RenewEvery time.Duration
	// Backoff is how long to wait between failed attempts.
	Backoff api.Backoff
}

// Run talks to the master until ctx is done. It returns only for
// ctx, or for an error retrying can't fix, such as a revoked
// certificate.
func (w *Worker) Run(ctx context.Context) error {
	if w.Backoff.Min == 0 {
		w.Backoff = api.Backoff{Min: time.Second, Max: 30 * time.Second}
	}
	go w.renewLoop(ctx)
	for ctx.Err() == nil {
		err := w.session(ctx)
		if ctx.Err() != nil {
			break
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

// session says hello and then polls for leases until something fails.
func (w *Worker) session(ctx context.Context) error {
	var reply api.HelloReply
	hello := api.Hello{Version: w.Version, Facts: w.Facts, Leases: []string{}, Cost: w.Cost}
	if _, err := w.Client.Do(ctx, http.MethodPost, api.PathHello, hello, &reply); err != nil {
		return err
	}
	slog.Info("Connected to the master", "master", w.Client.Base.String())
	w.Backoff.Reset()
	for {
		req := api.LeaseRequest{Free: map[string]float64{"threads": float64(runtime.NumCPU())}}
		got, err := w.Client.Do(ctx, http.MethodPost, api.PathLease, req, nil)
		if err != nil {
			return err
		}
		if got {
			// No lease kinds exist yet; a master that sends one is newer
			// than this worker.
			slog.Warn("The master offered work this worker can't do yet; update videoencoder")
		}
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
