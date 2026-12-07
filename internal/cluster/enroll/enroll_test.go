package enroll

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/conf"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
)

// TestMain doubles as the remote "videoencoder cluster join" when the
// SSH test runs this binary through a fake ssh.
func TestMain(m *testing.M) {
	if os.Getenv("ENROLL_TEST_JOIN") != "" {
		args := os.Args[1:] // cluster join --stdio --role R --name N
		role, name := args[4], args[6]
		if err := Join(os.Getenv("ENROLL_TEST_DIR"), os.Getenv("ENROLL_TEST_CONF"), role, name, os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func authority(t *testing.T) *Authority {
	t.Helper()
	dir := t.TempDir()
	ca, err := pki.NewCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := pki.LoadRegistry(filepath.Join(dir, pki.RegistryFile))
	if err != nil {
		t.Fatal(err)
	}
	return &Authority{CA: ca, Registry: reg, Master: "https://master.example:8443"}
}

// pipeJoin runs Join and Enroll against each other in process.
func pipeJoin(t *testing.T, a *Authority, hostDir, confDir string, asked, signed pki.Identity) (Message, error, error) {
	t.Helper()
	toHostR, toHostW := io.Pipe()
	fromHostR, fromHostW := io.Pipe()
	joinErr := make(chan error, 1)
	go func() {
		err := Join(hostDir, confDir, asked.Role, asked.Name, toHostR, fromHostW)
		fromHostW.Close()
		joinErr <- err
	}()
	m, err := a.Enroll(signed, toHostW, fromHostR)
	toHostW.Close()
	return m, err, <-joinErr
}

func TestEnroll(t *testing.T) {
	a := authority(t)
	hostDir, confDir := t.TempDir(), t.TempDir()
	id := pki.Identity{Role: pki.RoleWorker, Name: "render1"}
	m, err, joinErr := pipeJoin(t, a, hostDir, confDir, id, id)
	if err != nil || joinErr != nil {
		t.Fatalf("Enroll() = %v, Join() = %v", err, joinErr)
	}
	if m.Facts["os"] == "" || m.Facts["cpus"] == "" {
		t.Errorf("facts = %v, want os and cpus", m.Facts)
	}

	kp, err := pki.NewKeypair(filepath.Join(hostDir, pki.KeyFile), pki.OwnCert(hostDir, pki.RoleWorker))
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := kp.Leaf()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := pki.IdentityOf(leaf); err != nil || got != id {
		t.Errorf("certificate identity = %v, %v; want %v", got, err, id)
	}
	if !a.Registry.Known(pki.SerialText(leaf)) {
		t.Error("certificate isn't in the registry")
	}
	if ca, err := pki.LoadCert(filepath.Join(hostDir, pki.CACertFile)); err != nil || !ca.Equal(a.CA.Cert) {
		t.Errorf("saved CA = %v; want the authority's", err)
	}
	var w conf.Worker
	if err := conf.Load(filepath.Join(confDir, conf.WorkerFile), &w); err != nil || w.Master != a.Master {
		t.Errorf("worker.yaml master = %q, %v; want %q", w.Master, err, a.Master)
	}
	st, err := os.Stat(filepath.Join(hostDir, pki.KeyFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("key mode = %v, %v; want 0600", st.Mode().Perm(), err)
	}

	// Enrolling again keeps the key and leaves worker.yaml alone.
	keyBefore, _ := os.ReadFile(filepath.Join(hostDir, pki.KeyFile))
	os.WriteFile(filepath.Join(confDir, conf.WorkerFile), []byte("master: https://kept:8443\n"), 0o644)
	if _, err, joinErr := pipeJoin(t, a, hostDir, confDir, id, id); err != nil || joinErr != nil {
		t.Fatalf("second enroll: %v, %v", err, joinErr)
	}
	keyAfter, _ := os.ReadFile(filepath.Join(hostDir, pki.KeyFile))
	if string(keyBefore) != string(keyAfter) {
		t.Error("re-enrolling replaced the host's key")
	}
	if data, _ := os.ReadFile(filepath.Join(confDir, conf.WorkerFile)); !strings.Contains(string(data), "kept") {
		t.Error("re-enrolling replaced an existing worker.yaml")
	}
}

// A host enrolled as a worker and then as a client keeps both
// certificates, one per role, on the same key.
func TestEnrollBothRoles(t *testing.T) {
	a := authority(t)
	hostDir, confDir := t.TempDir(), t.TempDir()
	worker := pki.Identity{Role: pki.RoleWorker, Name: "scottdesk"}
	client := pki.Identity{Role: pki.RoleClient, Name: "scottdesk"}
	for _, id := range []pki.Identity{worker, client} {
		if _, err, joinErr := pipeJoin(t, a, hostDir, confDir, id, id); err != nil || joinErr != nil {
			t.Fatalf("enroll %v: %v, %v", id, err, joinErr)
		}
	}
	for _, id := range []pki.Identity{worker, client} {
		kp, err := pki.NewKeypair(filepath.Join(hostDir, pki.KeyFile), pki.OwnCert(hostDir, id.Role))
		if err != nil {
			t.Fatalf("%s keypair: %v", id.Role, err)
		}
		leaf, err := kp.Leaf()
		if err != nil {
			t.Fatal(err)
		}
		if got, err := pki.IdentityOf(leaf); err != nil || got != id {
			t.Errorf("%s certificate identity = %v, %v; want %v", id.Role, got, err, id)
		}
	}
	for _, f := range []string{conf.WorkerFile, conf.ClientFile} {
		if !conf.Exists(filepath.Join(confDir, f)) {
			t.Errorf("no %s", f)
		}
	}
}

func TestEnrollIdentityMismatch(t *testing.T) {
	a := authority(t)
	asked := pki.Identity{Role: pki.RoleWorker, Name: "render1"}
	signed := pki.Identity{Role: pki.RoleClient, Name: "render1"}
	_, err, joinErr := pipeJoin(t, a, t.TempDir(), t.TempDir(), asked, signed)
	if err == nil || joinErr == nil {
		t.Errorf("Enroll() = %v, Join() = %v; want both to fail", err, joinErr)
	}
	if len(a.Registry.Records()) != 0 {
		t.Error("a mismatched request was signed")
	}
}

func TestReceiveSkipsNoise(t *testing.T) {
	a := authority(t)
	id := pki.Identity{Role: pki.RoleClient, Name: "studio"}
	toHostR, toHostW := io.Pipe()
	fromHostR, fromHostW := io.Pipe()
	go func() {
		// A login script's chatter before join starts.
		io.WriteString(fromHostW, "Welcome to render1!\nLast login: today\n")
		Join(t.TempDir(), t.TempDir(), id.Role, id.Name, toHostR, fromHostW)
		fromHostW.Close()
	}()
	if _, err := a.Enroll(id, toHostW, fromHostR); err != nil {
		t.Errorf("Enroll() with a chatty login = %v", err)
	}
	toHostW.Close()
}

func TestSSH(t *testing.T) {
	a := authority(t)
	bin := t.TempDir()
	// A fake ssh: drop the host and "--", and run the command locally,
	// as the remote shell would.
	fake := filepath.Join(bin, "ssh")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nshift; shift\nexec /bin/sh -c \"$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hostDir, confDir := t.TempDir(), t.TempDir()
	t.Setenv("ENROLL_TEST_JOIN", "1")
	t.Setenv("ENROLL_TEST_DIR", hostDir)
	t.Setenv("ENROLL_TEST_CONF", confDir)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	id := pki.Identity{Role: pki.RoleWorker, Name: "render1"}
	if _, err := a.SSH(t.Context(), []string{fake}, "render1", self, id, os.Stderr); err != nil {
		t.Fatalf("SSH() = %v", err)
	}
	if !conf.Exists(filepath.Join(hostDir, pki.RoleCertFile(pki.RoleWorker))) {
		t.Error("no certificate on the host after SSH()")
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"render1":     "render1",
		"/usr/bin/x":  "/usr/bin/x",
		"a b":         "'a b'",
		"it's":        `'it'\''s'`,
		"":            "''",
		"$(rm -rf /)": "'$(rm -rf /)'",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}
