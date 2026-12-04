package master

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
	"github.com/scottlaird/videoencoder/internal/cluster/worker"
)

type testCluster struct {
	t    *testing.T
	dir  string
	ca   *pki.CA
	reg  *pki.Registry
	m    *Master
	base *url.URL

	server *pki.Keypair
	addr   string
	stop   func() // stops the master's Serve
}

func (c *testCluster) issue(id pki.Identity, dns ...string) *pki.Keypair {
	c.t.Helper()
	name := strings.ReplaceAll(id.String(), "/", "-")
	keyPath, certPath := filepath.Join(c.dir, name+".key"), filepath.Join(c.dir, name+".pem")
	key, err := pki.LoadOrMakeKey(keyPath)
	if err != nil {
		c.t.Fatal(err)
	}
	is := pki.Issue{ID: id, Public: key.Public(), DNS: dns}
	cert, err := c.ca.Sign(is, time.Now())
	if err != nil {
		c.t.Fatal(err)
	}
	if err := c.reg.Add(cert, nil); err != nil {
		c.t.Fatal(err)
	}
	if err := pki.WriteFile(certPath, pki.EncodeCert(cert), 0o644); err != nil {
		c.t.Fatal(err)
	}
	kp, err := pki.NewKeypair(keyPath, certPath)
	if err != nil {
		c.t.Fatal(err)
	}
	return kp
}

// newTestCluster starts a master; configure, if given, adjusts it
// before it starts serving.
func newTestCluster(t *testing.T, configure ...func(*Master)) *testCluster {
	t.Helper()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	c := &testCluster{t: t, dir: t.TempDir()}
	var err error
	if c.ca, err = pki.NewCA(time.Now()); err != nil {
		t.Fatal(err)
	}
	if c.reg, err = pki.LoadRegistry(filepath.Join(c.dir, pki.RegistryFile)); err != nil {
		t.Fatal(err)
	}
	c.server = c.issue(pki.Identity{Role: pki.RoleMaster}, "localhost")
	c.start("127.0.0.1:0", configure...)
	_, port, _ := net.SplitHostPort(c.addr)
	c.base = &url.URL{Scheme: "https", Host: net.JoinHostPort("localhost", port)}
	return c
}

// start runs a new master on addr.
func (c *testCluster) start(addr string, configure ...func(*Master)) {
	t := c.t
	t.Helper()
	m := New(c.ca, c.reg, c.server, "test")
	m.poll = 200 * time.Millisecond
	if c.m != nil {
		m.Paths = c.m.Paths
	}
	for _, f := range configure {
		f(m)
	}
	var ln net.Listener
	var err error
	for range 50 { // the old master's port may take a moment to free
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	c.m, c.addr = m, ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Serve(ctx, ln) }()
	stopped := false
	c.stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve() = %v", err)
		}
	}
	t.Cleanup(c.stop)
}

// restart stops the master and starts a new one, knowing nothing, on
// the same port.
func (c *testCluster) restart(configure ...func(*Master)) {
	c.t.Helper()
	c.stop()
	c.start(c.addr, configure...)
}

func (c *testCluster) client(kp *pki.Keypair) *api.Client {
	return api.NewClient(c.base, pki.ClientConfig(kp, c.ca.Cert))
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWorkerConnects(t *testing.T) {
	c := newTestCluster(t)
	own := c.issue(pki.Identity{Role: pki.RoleWorker, Name: "render1"})
	w := &worker.Worker{Client: c.client(own), Own: own, Version: "v1", Facts: map[string]string{"os": "linux", "cpus": "16"}, Cost: 3}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	waitFor(t, "the worker to connect", func() bool {
		ws := c.m.Workers()
		return len(ws) == 1 && ws[0].Connected
	})
	// It stays connected across several lease polls.
	time.Sleep(3 * c.m.poll)
	ws := c.m.Workers()
	if len(ws) != 1 || !ws[0].Connected || ws[0].Name != "render1" || ws[0].Cost != 3 || ws[0].Facts["cpus"] != "16" {
		t.Errorf("Workers() = %+v", ws)
	}

	// A client sees it; a worker may not ask.
	client := c.issue(pki.Identity{Role: pki.RoleClient, Name: "studio"})
	var listed []api.Worker
	if _, err := c.client(client).Do(ctx, http.MethodGet, api.PathWorkers, nil, &listed); err != nil || len(listed) != 1 {
		t.Errorf("GET workers as a client = %v, %v", listed, err)
	}
	var e *api.Error
	if _, err := c.client(own).Do(ctx, http.MethodGet, api.PathWorkers, nil, &listed); !errors.As(err, &e) || e.Status != http.StatusForbidden {
		t.Errorf("GET workers as a worker = %v, want 403", err)
	}
	// And a client may not pose as a worker.
	if _, err := c.client(client).Do(ctx, http.MethodPost, api.PathHello, api.Hello{}, nil); !errors.As(err, &e) || e.Status != http.StatusForbidden {
		t.Errorf("hello as a client = %v, want 403", err)
	}

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run() = %v, want context.Canceled", err)
	}
	waitFor(t, "the worker to show as gone", func() bool {
		c.m.mu.Lock()
		defer c.m.mu.Unlock()
		return c.m.workers["render1"].polling == 0
	})
}

func TestProtocolMismatch(t *testing.T) {
	c := newTestCluster(t)
	own := c.issue(pki.Identity{Role: pki.RoleClient, Name: "studio"})
	cl := c.client(own)
	req, _ := http.NewRequest(http.MethodGet, c.base.JoinPath(api.PathWorkers).String(), nil)
	req.Header.Set(api.ProtocolHeader, "99")
	resp, err := cl.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("status = %d, want 426", resp.StatusCode)
	}
}

func TestRenew(t *testing.T) {
	c := newTestCluster(t)
	own := c.issue(pki.Identity{Role: pki.RoleWorker, Name: "render1"})
	before, _ := own.Leaf()
	cl := c.client(own)
	// Not due yet: nothing happens.
	if err := worker.Renew(context.Background(), cl, own, time.Now()); err != nil {
		t.Fatal(err)
	}
	if now, _ := own.Leaf(); pki.SerialText(now) != pki.SerialText(before) {
		t.Error("renewed a certificate that wasn't due")
	}
	time.Sleep(10 * time.Millisecond) // a distinct mtime for the new file
	if err := worker.Renew(context.Background(), cl, own, time.Now().Add(300*24*time.Hour)); err != nil {
		t.Fatalf("Renew() = %v", err)
	}
	after, err := own.Leaf()
	if err != nil || pki.SerialText(after) == pki.SerialText(before) {
		t.Fatalf("certificate after renewal: %v, %v", after, err)
	}
	if id, err := pki.IdentityOf(after); err != nil || id != (pki.Identity{Role: pki.RoleWorker, Name: "render1"}) {
		t.Errorf("renewed identity = %v, %v", id, err)
	}
	if !c.reg.Known(pki.SerialText(after)) {
		t.Error("renewed certificate isn't registered")
	}
	// The new certificate works.
	if _, err := cl.Do(context.Background(), http.MethodPost, api.PathHello, api.Hello{}, nil); err != nil {
		t.Errorf("hello with the renewed certificate = %v", err)
	}
}

func TestStatusPage(t *testing.T) {
	c := newTestCluster(t)
	c.m.workers["render1"] = &workerState{Worker: api.Worker{Name: "render1", State: "ready", Cost: 1, LastSeen: time.Now()}}
	s := httptest.NewServer(c.m.StatusHandler())
	defer s.Close()

	resp, err := http.Get(s.URL + "/status.json")
	if err != nil {
		t.Fatal(err)
	}
	var st Status
	err = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if err != nil || len(st.Workers) != 1 || st.Workers[0].Name != "render1" {
		t.Errorf("status.json = %+v, %v", st, err)
	}
	resp, err = http.Get(s.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "<title>") {
		t.Errorf("GET / = %d", resp.StatusCode)
	}
	// Nothing on the status port accepts writes, and no API path is
	// reachable through it.
	for _, tt := range []struct{ method, path string }{
		{http.MethodPost, "/status.json"},
		{http.MethodPost, api.PathHello},
		{http.MethodGet, api.PathWorkers},
		{http.MethodPost, api.PathRenew},
	} {
		req, _ := http.NewRequest(tt.method, s.URL+tt.path, strings.NewReader("{}"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s on the status port = %d, want 404 or 405", tt.method, tt.path, resp.StatusCode)
		}
	}
}

func TestRenewOwn(t *testing.T) {
	c := newTestCluster(t, func(m *Master) {
		m.now = func() time.Time { return time.Now().Add(80 * 24 * time.Hour) }
	})
	before, _ := c.m.Server.Leaf()
	time.Sleep(10 * time.Millisecond)
	if err := c.m.RenewOwn(c.m.Server.KeyPath, c.m.Server.CertPath); err != nil {
		t.Fatal(err)
	}
	after, err := c.m.Server.Leaf()
	if err != nil || pki.SerialText(after) == pki.SerialText(before) || after.DNSNames[0] != "localhost" {
		t.Errorf("master certificate after RenewOwn: %v, %v", after, err)
	}
}
