package master

import (
	"context"
	"crypto/tls"
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

//go:embed status.html
var statusPage []byte

// Status is what the status page shows. It holds nothing secret:
// names, facts and progress, never certificates, keys or credentials.
type Status struct {
	Version string            `json:"version"`
	Now     time.Time         `json:"now"`
	Workers []api.Worker      `json:"workers"`
	Running []api.Running     `json:"running"`
	Queued  int               `json:"queued"`
	Goals   []api.GoalSummary `json:"goals"`
}

// Status is the master's current status.
func (m *Master) Status() Status {
	return Status{Version: m.Version, Now: m.now(), Workers: m.Workers(), Running: m.Running(), Queued: m.Queued(), Goals: m.Goals()}
}

// StatusHandler is the read-only status page. It's a separate mux from
// the API, holding none of the API's handlers, so nothing reachable
// through it can change anything, and it needs no authentication.
func (m *Master) StatusHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
		w.Write(statusPage)
	})
	mux.HandleFunc("GET /status.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(m.Status())
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			data, err := json.Marshal(m.Status())
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-t.C:
			}
		}
	})
	// Only GET and HEAD reach the routes above; anything else is 405
	// from the mux, and unknown paths are 404.
	return mux
}

// ServeStatus runs the status page on ln until ctx is done, over HTTPS
// with the master's certificate if useTLS is set.
func (m *Master) ServeStatus(ctx context.Context, ln net.Listener, useTLS bool) error {
	srv := &http.Server{Handler: m.StatusHandler(), ReadHeaderTimeout: 10 * time.Second}
	if useTLS {
		cfg := &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return m.Server.Certificate()
			},
		}
		ln = tls.NewListener(ln, cfg)
	}
	return serve(ctx, srv, ln)
}
