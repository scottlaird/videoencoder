package pki

import (
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Files in a cluster directory, ~/.config/videoencoder/cluster/ by
// default. The master has all of them; workers and clients have only
// their own key and certificate and the CA certificate.
const (
	CAKeyFile     = "ca.key"
	CACertFile    = "ca.pem"
	ServerKeyFile = "server.key"
	ServerCert    = "server.pem"
	RegistryFile  = "registry.json"
	KeyFile       = "key.pem"
	// CertFile is where versions before per-role files kept a host's
	// one certificate; OwnCert still reads it.
	CertFile = "cert.pem"
)

// RoleCertFile is the file for a host's certificate in role, such as
// "worker.pem". Each role has its own, so a host that is both a worker
// and a client keeps both; they share KeyFile.
func RoleCertFile(role string) string { return role + ".pem" }

// OwnCert is the path of this host's certificate in role in dir: the
// role's own file, or the older shared CertFile if the role has no file
// yet and CertFile is for that role.
func OwnCert(dir, role string) string {
	path := filepath.Join(dir, RoleCertFile(role))
	if _, err := os.Stat(path); err == nil {
		return path
	}
	legacy := filepath.Join(dir, CertFile)
	if cert, err := LoadCert(legacy); err == nil {
		if id, err := IdentityOf(cert); err == nil && id.Role == role {
			return legacy
		}
	}
	return path
}

// DefaultDir is $XDG_CONFIG_HOME/videoencoder/cluster, or
// ~/.config/videoencoder/cluster.
func DefaultDir() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "videoencoder", "cluster")
}

// SaveCA writes the CA's key (mode 0600) and certificate into dir. It
// refuses to replace an existing CA key.
func SaveCA(dir string, ca *CA) error {
	keyPath := filepath.Join(dir, CAKeyFile)
	if _, err := os.Stat(keyPath); err == nil {
		return fmt.Errorf("%s already exists; a new CA would orphan every certificate it issued", keyPath)
	}
	key, err := EncodeKey(ca.Key)
	if err != nil {
		return err
	}
	if err := WriteFile(keyPath, key, 0o600); err != nil {
		return err
	}
	return WriteFile(filepath.Join(dir, CACertFile), EncodeCert(ca.Cert), 0o644)
}

// LoadCA reads the CA from dir.
func LoadCA(dir string) (*CA, error) {
	cert, err := LoadCert(filepath.Join(dir, CACertFile))
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, CAKeyFile))
	if err != nil {
		return nil, err
	}
	key, err := ParseKey(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, CAKeyFile), err)
	}
	if !key.PublicKey().Equal(cert.PublicKey) {
		return nil, fmt.Errorf("%s doesn't match %s", CAKeyFile, CACertFile)
	}
	return &CA{Cert: cert, Key: key}, nil
}

// LoadCert reads a PEM certificate file.
func LoadCert(path string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cert, err := ParseCert(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cert, nil
}

// LoadOrMakeKey reads the ML-DSA key at path, or makes one and writes
// it with mode 0600 if there is none.
func LoadOrMakeKey(path string) (*mldsa.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		key, err := ParseKey(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return key, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key, err := NewKey()
	if err != nil {
		return nil, err
	}
	pemKey, err := EncodeKey(key)
	if err != nil {
		return nil, err
	}
	if err := WriteFile(path, pemKey, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

// Keypair is a certificate and its key in files, reloaded when the
// certificate file changes, so a renewal takes effect without a
// restart.
type Keypair struct {
	KeyPath, CertPath string

	mu      sync.Mutex
	cert    *tls.Certificate
	modTime time.Time
}

// NewKeypair loads the pair at keyPath and certPath.
func NewKeypair(keyPath, certPath string) (*Keypair, error) {
	k := &Keypair{KeyPath: keyPath, CertPath: certPath}
	if _, err := k.Certificate(); err != nil {
		return nil, err
	}
	return k, nil
}

// Certificate returns the current pair, reloading it if the
// certificate file has changed.
func (k *Keypair) Certificate() (*tls.Certificate, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	st, err := os.Stat(k.CertPath)
	if err != nil {
		if k.cert != nil {
			return k.cert, nil
		}
		return nil, err
	}
	if k.cert != nil && st.ModTime().Equal(k.modTime) {
		return k.cert, nil
	}
	c, err := tls.LoadX509KeyPair(k.CertPath, k.KeyPath)
	if err != nil {
		if k.cert != nil {
			return k.cert, nil // mid-renewal; keep the old one
		}
		return nil, err
	}
	k.cert, k.modTime = &c, st.ModTime()
	return k.cert, nil
}

// Leaf is the current certificate, parsed.
func (k *Keypair) Leaf() (*x509.Certificate, error) {
	c, err := k.Certificate()
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(c.Certificate[0])
}

// Record is one issued certificate in the registry.
type Record struct {
	Serial   string    `json:"serial"`
	Role     string    `json:"role"`
	Name     string    `json:"name,omitempty"`
	Issued   time.Time `json:"issued"`
	NotAfter time.Time `json:"not_after"`
	Revoked  bool      `json:"revoked,omitempty"`
	// Facts is what the host reported when it enrolled: OS, CPUs and
	// the like, for display.
	Facts map[string]string `json:"facts,omitempty"`
}

// Registry is every certificate the CA has issued, kept in
// registry.json. The master checks it on every handshake, so revoking
// a certificate needs no CRL.
//
// A running master sees changes other processes make to the file, such
// as "cluster remove" revoking a host, on its next check.
type Registry struct {
	path string

	mu      sync.Mutex
	records []Record
	revoked map[string]bool
	modTime time.Time
}

// LoadRegistry reads the registry at path; a missing file is empty.
func LoadRegistry(path string) (*Registry, error) {
	r := &Registry{path: path, revoked: map[string]bool{}}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.reloadLocked(); err != nil {
		return nil, err
	}
	return r, nil
}

// reloadLocked rereads the file if it changed since it was last read.
func (r *Registry) reloadLocked() error {
	st, err := os.Stat(r.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.ModTime().Equal(r.modTime) && r.records != nil {
		return nil
	}
	data, err := os.ReadFile(r.path)
	if err != nil {
		return err
	}
	var records []Record
	if err := json.Unmarshal(data, &records); err != nil {
		return fmt.Errorf("%s: %w", r.path, err)
	}
	r.records, r.modTime = records, st.ModTime()
	r.revoked = map[string]bool{}
	for _, rec := range r.records {
		if rec.Revoked {
			r.revoked[rec.Serial] = true
		}
	}
	return nil
}

// fresh rereads the file if it changed. A failed reread keeps what was
// read before, with a warning, rather than locking everyone out.
func (r *Registry) fresh() {
	if err := r.reloadLocked(); err != nil {
		slog.Warn("Couldn't reread the certificate registry", "err", err)
	}
}

// Add records cert, with the facts its holder reported, and saves.
func (r *Registry) Add(cert *x509.Certificate, facts map[string]string) error {
	id, err := IdentityOf(cert)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fresh()
	r.records = append(r.records, Record{
		Serial: SerialText(cert), Role: id.Role, Name: id.Name,
		Issued: cert.NotBefore.UTC(), NotAfter: cert.NotAfter.UTC(), Facts: facts,
	})
	return r.saveLocked()
}

// Revoke marks every certificate issued to id revoked, and saves. It
// reports how many it revoked.
func (r *Registry) Revoke(id Identity) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fresh()
	n := 0
	for i := range r.records {
		rec := &r.records[i]
		if rec.Role == id.Role && rec.Name == id.Name && !rec.Revoked {
			rec.Revoked = true
			r.revoked[rec.Serial] = true
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	return n, r.saveLocked()
}

// Revoked reports whether the certificate with serial was revoked.
func (r *Registry) Revoked(serial string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fresh()
	return r.revoked[serial]
}

// Known reports whether the CA issued serial. A certificate the
// registry doesn't know, from a lost registry or a different master
// with the same CA, is refused.
func (r *Registry) Known(serial string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fresh()
	for _, rec := range r.records {
		if rec.Serial == serial {
			return true
		}
	}
	return false
}

// Records returns a copy of every record, newest last.
func (r *Registry) Records() []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fresh()
	return slices.Clone(r.records)
}

func (r *Registry) saveLocked() error {
	data, err := json.MarshalIndent(r.records, "", "  ")
	if err != nil {
		return err
	}
	if err := WriteFile(r.path, append(data, '\n'), 0o644); err != nil {
		return err
	}
	if st, err := os.Stat(r.path); err == nil {
		r.modTime = st.ModTime()
	}
	return nil
}
