package pki

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cluster is a CA in a temporary directory, with helpers to issue
// keypairs into files.
type cluster struct {
	t        *testing.T
	dir      string
	ca       *CA
	registry *Registry
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	dir := t.TempDir()
	ca, err := NewCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveCA(dir, ca); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadRegistry(filepath.Join(dir, RegistryFile))
	if err != nil {
		t.Fatal(err)
	}
	return &cluster{t: t, dir: dir, ca: ca, registry: reg}
}

// issue makes a key, has the CA sign it as is, records it, and returns
// the pair as files.
func (c *cluster) issue(name string, is Issue) *Keypair {
	c.t.Helper()
	keyPath := filepath.Join(c.dir, name+".key")
	key, err := LoadOrMakeKey(keyPath)
	if err != nil {
		c.t.Fatal(err)
	}
	is.Public = key.Public()
	cert, err := c.ca.Sign(is, time.Now())
	if err != nil {
		c.t.Fatal(err)
	}
	if err := c.registry.Add(cert, nil); err != nil {
		c.t.Fatal(err)
	}
	certPath := filepath.Join(c.dir, name+".pem")
	if err := WriteFile(certPath, EncodeCert(cert), 0o644); err != nil {
		c.t.Fatal(err)
	}
	kp, err := NewKeypair(keyPath, certPath)
	if err != nil {
		c.t.Fatal(err)
	}
	return kp
}

func masterIssue() Issue {
	return Issue{ID: Identity{Role: RoleMaster}, DNS: []string{"localhost"}, IPs: []net.IP{net.IPv4(127, 0, 0, 1)}}
}

// serve starts an HTTPS server with the master's config, answering
// with the caller's identity.
func (c *cluster) serve(server *Keypair, accept ...string) *httptest.Server {
	c.t.Helper()
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _, err := PeerIdentity(r.TLS)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		io.WriteString(w, id.String())
	}))
	s.TLS = ServerConfig(server, c.ca.Cert, c.registry, accept...)
	s.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are the point
	s.StartTLS()
	c.t.Cleanup(s.Close)
	return s
}

func get(t *testing.T, url string, cfg *tls.Config) (string, error) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func TestHandshake(t *testing.T) {
	c := newCluster(t)
	server := c.issue("server", masterIssue())
	worker := c.issue("render1", Issue{ID: Identity{Role: RoleWorker, Name: "render1"}})
	client := c.issue("studio", Issue{ID: Identity{Role: RoleClient, Name: "studio"}})
	s := c.serve(server, RoleWorker, RoleClient)
	url := strings.Replace(s.URL, "127.0.0.1", "localhost", 1)

	for _, tt := range []struct {
		kp   *Keypair
		want string
	}{{worker, "worker/render1"}, {client, "client/studio"}} {
		got, err := get(t, url, ClientConfig(tt.kp, c.ca.Cert))
		if err != nil || got != tt.want {
			t.Errorf("GET as %s = %q, %v", tt.want, got, err)
		}
	}

	// The handshake is post-quantum: hybrid key exchange, and ML-DSA
	// certificates on both sides.
	conn, err := tls.Dial("tcp", strings.TrimPrefix(url, "https://"), ClientConfig(worker, c.ca.Cert))
	if err != nil {
		t.Fatal(err)
	}
	cs := conn.ConnectionState()
	conn.Close()
	if cs.CurveID != tls.X25519MLKEM768 {
		t.Errorf("key exchange = %v, want X25519MLKEM768", cs.CurveID)
	}
	if got := cs.PeerCertificates[0].SignatureAlgorithm; got != x509.MLDSA65 {
		t.Errorf("server certificate signed with %v, want ML-DSA-65", got)
	}
	if _, ok := cs.PeerCertificates[0].PublicKey.(*mldsa.PublicKey); !ok {
		t.Errorf("server key is %T, want ML-DSA", cs.PeerCertificates[0].PublicKey)
	}
	// A client that offers only classical key exchange is refused.
	classical := ClientConfig(worker, c.ca.Cert)
	classical.CurvePreferences = []tls.CurveID{tls.X25519}
	if _, err := get(t, url, classical); err == nil {
		t.Error("connected with classical-only key exchange")
	}

	// Revoking a worker shuts it out on the next handshake.
	if n, err := c.registry.Revoke(Identity{Role: RoleWorker, Name: "render1"}); n != 1 || err != nil {
		t.Fatalf("Revoke() = %d, %v", n, err)
	}
	if _, err := get(t, url, ClientConfig(worker, c.ca.Cert)); err == nil {
		t.Error("revoked worker connected")
	}

	// A role the server doesn't accept.
	only := c.serve(server, RoleWorker)
	if _, err := get(t, strings.Replace(only.URL, "127.0.0.1", "localhost", 1), ClientConfig(client, c.ca.Cert)); err == nil {
		t.Error("client connected to a worker-only server")
	}
}

func TestUnregisteredCertRefused(t *testing.T) {
	c := newCluster(t)
	server := c.issue("server", masterIssue())
	s := c.serve(server, RoleWorker)

	// Signed by the CA but never recorded, as after a lost registry.
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := c.ca.Sign(Issue{ID: Identity{Role: RoleWorker, Name: "ghost"}, Public: key.Public()}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, _ := EncodeKey(key)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "k"), keyPEM, 0o600)
	os.WriteFile(filepath.Join(dir, "c"), EncodeCert(cert), 0o644)
	ghost, err := NewKeypair(filepath.Join(dir, "k"), filepath.Join(dir, "c"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := get(t, strings.Replace(s.URL, "127.0.0.1", "localhost", 1), ClientConfig(ghost, c.ca.Cert)); err == nil {
		t.Error("unregistered certificate connected")
	}
}

func TestClientRejectsNonMasterServer(t *testing.T) {
	c := newCluster(t)
	// A worker's key used as a server: the CA signed it, but it isn't
	// the master. Give it a server certificate with the worker role by
	// signing directly, bypassing Sign's address rule.
	impostor := c.issue("impostor", Issue{ID: Identity{Role: RoleWorker, Name: "impostor"}})
	worker := c.issue("render1", Issue{ID: Identity{Role: RoleWorker, Name: "render1"}})
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	ic, err := impostor.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	s.TLS = &tls.Config{Certificates: []tls.Certificate{*ic}}
	s.StartTLS()
	defer s.Close()
	cfg := ClientConfig(worker, c.ca.Cert)
	cfg.InsecureSkipVerify = true // skip the hostname check to reach the role check
	cfg.VerifyPeerCertificate = nil
	if _, err := get(t, s.URL, cfg); err == nil || !strings.Contains(err.Error(), "not the master") {
		t.Errorf("GET from an impostor = %v, want a role error", err)
	}
	// And with normal verification, the wrong certificate fails too.
	if _, err := get(t, s.URL, ClientConfig(worker, c.ca.Cert)); err == nil {
		t.Error("connected to an impostor")
	}
}

func TestSignRules(t *testing.T) {
	c := newCluster(t)
	key, _ := NewKey()
	pub := key.Public()
	edPub, _, _ := ed25519.GenerateKey(rand.Reader)
	weak, _ := mldsa.GenerateKey(mldsa.MLDSA44())
	tests := []struct {
		name string
		is   Issue
		ok   bool
	}{
		{"worker", Issue{ID: Identity{Role: RoleWorker, Name: "render1"}, Public: pub}, true},
		{"bad name", Issue{ID: Identity{Role: RoleWorker, Name: "Render 1"}, Public: pub}, false},
		{"unknown role", Issue{ID: Identity{Role: "admin", Name: "x"}, Public: pub}, false},
		{"worker with address", Issue{ID: Identity{Role: RoleWorker, Name: "a"}, Public: pub, DNS: []string{"a"}}, false},
		{"master without address", Issue{ID: Identity{Role: RoleMaster}, Public: pub}, false},
		{"master named", Issue{ID: Identity{Role: RoleMaster, Name: "x"}, Public: pub, DNS: []string{"a"}}, false},
		{"Ed25519 key", Issue{ID: Identity{Role: RoleWorker, Name: "a"}, Public: edPub}, false},
		{"ML-DSA-44 key", Issue{ID: Identity{Role: RoleWorker, Name: "a"}, Public: weak.Public()}, false},
	}
	for _, tt := range tests {
		cert, err := c.ca.Sign(tt.is, time.Now())
		if (err == nil) != tt.ok {
			t.Errorf("%s: Sign() = %v, want ok %v", tt.name, err, tt.ok)
			continue
		}
		if err != nil {
			continue
		}
		id, err := IdentityOf(cert)
		if err != nil || id != tt.is.ID {
			t.Errorf("%s: IdentityOf() = %v, %v; want %v", tt.name, id, err, tt.is.ID)
		}
		if _, err := cert.Verify(x509.VerifyOptions{Roots: pool(c.ca.Cert), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			t.Errorf("%s: certificate doesn't verify: %v", tt.name, err)
		}
	}
}

func pool(ca *x509.Certificate) *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca)
	return p
}

func TestCAFiles(t *testing.T) {
	c := newCluster(t)
	loaded, err := LoadCA(c.dir)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Cert.Equal(c.ca.Cert) || !loaded.Key.Equal(c.ca.Key) {
		t.Error("LoadCA() returned a different CA")
	}
	if err := SaveCA(c.dir, c.ca); err == nil {
		t.Error("SaveCA() over an existing CA = nil, want an error")
	}
	st, err := os.Stat(filepath.Join(c.dir, CAKeyFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("CA key mode = %v, %v; want 0600", st.Mode().Perm(), err)
	}
	reg, err := LoadRegistry(filepath.Join(c.dir, RegistryFile))
	if err != nil {
		t.Fatal(err)
	}
	c.issue("w", Issue{ID: Identity{Role: RoleWorker, Name: "w"}})
	if reg, err = LoadRegistry(filepath.Join(c.dir, RegistryFile)); err != nil || len(reg.Records()) != 1 {
		t.Errorf("registry after one issue: %v, %v", reg.Records(), err)
	}
}

func TestRequest(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	data, err := NewRequest(key, "render1")
	if err != nil {
		t.Fatal(err)
	}
	req, err := ParseRequest(data)
	if err != nil {
		t.Fatal(err)
	}
	if !key.PublicKey().Equal(req.PublicKey) {
		t.Error("request carries a different public key")
	}
	if _, err := ParseRequest([]byte("junk")); err == nil {
		t.Error("ParseRequest(junk) = nil error")
	}
}

func TestRenewDueAndReload(t *testing.T) {
	c := newCluster(t)
	kp := c.issue("w", Issue{ID: Identity{Role: RoleWorker, Name: "w"}})
	leaf, err := kp.Leaf()
	if err != nil {
		t.Fatal(err)
	}
	if RenewDue(leaf, time.Now()) {
		t.Error("a new certificate is due for renewal")
	}
	if !RenewDue(leaf, time.Now().Add(250*24*time.Hour)) {
		t.Error("a certificate 250 days into a year isn't due")
	}

	// A renewed certificate replaces the file; the keypair picks it up.
	key, _ := LoadOrMakeKey(kp.KeyPath)
	renewed, err := c.ca.Sign(Issue{ID: Identity{Role: RoleWorker, Name: "w"}, Public: key.Public()}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // a distinct mtime
	if err := WriteFile(kp.CertPath, EncodeCert(renewed), 0o644); err != nil {
		t.Fatal(err)
	}
	now, err := kp.Leaf()
	if err != nil || SerialText(now) != SerialText(renewed) {
		t.Errorf("after renewal Leaf() serial = %v, %v; want %s", SerialText(now), err, SerialText(renewed))
	}
}

func TestRegistrySeesOtherWriters(t *testing.T) {
	c := newCluster(t)
	kp := c.issue("w", Issue{ID: Identity{Role: RoleWorker, Name: "w"}})
	leaf, _ := kp.Leaf()
	// Another process, such as "cluster remove", revokes it.
	other, err := LoadRegistry(filepath.Join(c.dir, RegistryFile))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // a distinct mtime
	if n, err := other.Revoke(Identity{Role: RoleWorker, Name: "w"}); n != 1 || err != nil {
		t.Fatalf("Revoke() = %d, %v", n, err)
	}
	if !c.registry.Revoked(SerialText(leaf)) {
		t.Error("the first registry didn't see the other's revocation")
	}
}

// OwnCert prefers the role's own file and falls back to the older
// shared cert.pem only when that certificate is for the role.
func TestOwnCert(t *testing.T) {
	c := newCluster(t)
	dir := t.TempDir()
	worker := c.issue("w", Issue{ID: Identity{Role: RoleWorker, Name: "render1"}})
	data, err := os.ReadFile(worker.CertPath)
	if err != nil {
		t.Fatal(err)
	}

	own := filepath.Join(dir, RoleCertFile(RoleWorker))
	if got := OwnCert(dir, RoleWorker); got != own {
		t.Errorf("no files: OwnCert(worker) = %q, want %q", got, own)
	}

	legacy := filepath.Join(dir, CertFile)
	if err := WriteFile(legacy, data, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ role, want string }{
		{RoleWorker, legacy},
		{RoleClient, filepath.Join(dir, RoleCertFile(RoleClient))},
	} {
		if got := OwnCert(dir, tc.role); got != tc.want {
			t.Errorf("legacy worker cert.pem: OwnCert(%s) = %q, want %q", tc.role, got, tc.want)
		}
	}

	if err := WriteFile(own, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := OwnCert(dir, RoleWorker); got != own {
		t.Errorf("both files: OwnCert(worker) = %q, want %q", got, own)
	}
}
