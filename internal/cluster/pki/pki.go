// Package pki is the cluster's private certificate authority: the CA
// the master holds, the certificates it issues to the master, workers
// and clients, the registry of what it has issued, and the TLS
// settings each side uses to check the other.
//
// Every certificate names its holder's role in a URI SAN,
// videoencoder://role/<role>[/<name>], so a client certificate signed
// by the same CA can never pass as the master.
//
// Every key is ML-DSA-65 (FIPS 204), so certificates and TLS
// handshake signatures are post-quantum; key exchange is pinned to the
// X25519MLKEM768 hybrid.
package pki

import (
	"crypto"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Roles a certificate can hold.
const (
	RoleMaster = "master"
	RoleWorker = "worker"
	RoleClient = "client"
)

// Lifetimes of the certificates the CA issues.
const (
	CALifetime     = 10 * 365 * 24 * time.Hour
	MasterLifetime = 90 * 24 * time.Hour
	MemberLifetime = 365 * 24 * time.Hour // workers and clients
)

const uriScheme = "videoencoder"

// Identity is who a certificate is for. The master's Name is "".
type Identity struct {
	Role string
	Name string
}

func (id Identity) String() string {
	if id.Name == "" {
		return id.Role
	}
	return id.Role + "/" + id.Name
}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)

// Validate checks that id is a role this CA issues and, for workers
// and clients, that the name is usable in a URI and a file name.
func (id Identity) Validate() error {
	switch id.Role {
	case RoleMaster:
		if id.Name != "" {
			return errors.New("the master's identity has no name")
		}
		return nil
	case RoleWorker, RoleClient:
		if !namePattern.MatchString(id.Name) {
			return fmt.Errorf("%q isn't a valid %s name (lowercase letters, digits, '.' and '-')", id.Name, id.Role)
		}
		return nil
	}
	return fmt.Errorf("unknown role %q", id.Role)
}

// URI is id as the certificate's URI SAN.
func (id Identity) URI() *url.URL {
	p := "/" + id.Role
	if id.Name != "" {
		p += "/" + id.Name
	}
	return &url.URL{Scheme: uriScheme, Host: "role", Path: p}
}

// IdentityOf reads the identity from cert's URI SAN.
func IdentityOf(cert *x509.Certificate) (Identity, error) {
	var found []Identity
	for _, u := range cert.URIs {
		if u.Scheme != uriScheme || u.Host != "role" {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
		id := Identity{Role: parts[0]}
		if len(parts) == 2 {
			id.Name = parts[1]
		} else if len(parts) > 2 {
			return Identity{}, fmt.Errorf("malformed role URI %q", u)
		}
		if err := id.Validate(); err != nil {
			return Identity{}, err
		}
		found = append(found, id)
	}
	if len(found) != 1 {
		return Identity{}, fmt.Errorf("certificate %s has %d role URIs, want 1", cert.SerialNumber.Text(16), len(found))
	}
	return found[0], nil
}

// Params is the ML-DSA parameter set for every key in the cluster.
var Params = mldsa.MLDSA65()

// CA is the cluster's certificate authority.
type CA struct {
	Cert *x509.Certificate
	Key  *mldsa.PrivateKey
}

// NewCA makes a CA with a new key, valid from now for CALifetime.
func NewCA(now time.Time) (*CA, error) {
	key, err := NewKey()
	if err != nil {
		return nil, err
	}
	serial, err := NewSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "videoencoder cluster CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(CALifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.PublicKey(), key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &CA{Cert: cert, Key: key}, nil
}

// Issue is what the CA needs to sign a certificate.
type Issue struct {
	ID     Identity
	Public crypto.PublicKey // from the holder's certificate request
	// Lifetime defaults to the role's.
	Lifetime time.Duration
	// DNS and IPs are the master's addresses; only the master's
	// certificate has them.
	DNS []string
	IPs []net.IP
}

// Sign issues a certificate for is, valid from now. The CA decides the
// identity: whatever a request asked for is ignored.
func (ca *CA) Sign(is Issue, now time.Time) (*x509.Certificate, error) {
	if err := is.ID.Validate(); err != nil {
		return nil, err
	}
	if pub, ok := is.Public.(*mldsa.PublicKey); !ok || pub.Parameters() != Params {
		return nil, fmt.Errorf("want an %s public key, not %s", Params, keyType(is.Public))
	}
	if is.ID.Role != RoleMaster && (len(is.DNS) > 0 || len(is.IPs) > 0) {
		return nil, errors.New("only the master's certificate has addresses")
	}
	if is.ID.Role == RoleMaster && len(is.DNS) == 0 && len(is.IPs) == 0 {
		return nil, errors.New("the master's certificate needs at least one address")
	}
	life := is.Lifetime
	if life == 0 {
		life = MemberLifetime
		if is.ID.Role == RoleMaster {
			life = MasterLifetime
		}
	}
	serial, err := NewSerial()
	if err != nil {
		return nil, err
	}
	usage := x509.ExtKeyUsageClientAuth
	if is.ID.Role == RoleMaster {
		usage = x509.ExtKeyUsageServerAuth
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: is.ID.String()},
		NotBefore:    now.Add(-time.Hour), // allow for clock skew
		NotAfter:     now.Add(life),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		URIs:         []*url.URL{is.ID.URI()},
		DNSNames:     is.DNS,
		IPAddresses:  is.IPs,
	}
	if tmpl.NotAfter.After(ca.Cert.NotAfter) {
		tmpl.NotAfter = ca.Cert.NotAfter
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, is.Public, ca.Key)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

// NewSerial is a random 128-bit serial number.
func NewSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
}

// SerialText is how serials are written in the registry and logs.
func SerialText(cert *x509.Certificate) string { return cert.SerialNumber.Text(16) }

// NewKey makes a key for a certificate request.
func NewKey() (*mldsa.PrivateKey, error) {
	return mldsa.GenerateKey(Params)
}

// keyType names a key's type for errors.
func keyType(k any) string {
	switch k := k.(type) {
	case *mldsa.PublicKey:
		return k.Parameters().String()
	case *mldsa.PrivateKey:
		return k.PublicKey().Parameters().String()
	}
	return fmt.Sprintf("%T", k)
}

// NewRequest makes a certificate request for key. Its subject is only
// a hint for whoever reads it; the CA decides the identity.
func NewRequest(key *mldsa.PrivateKey, hint string) ([]byte, error) {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: hint},
	}, key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// ParseRequest parses and checks the signature of a PEM certificate
// request.
func ParseRequest(data []byte) (*x509.CertificateRequest, error) {
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "CERTIFICATE REQUEST" {
		return nil, errors.New("no PEM certificate request")
	}
	req, err := x509.ParseCertificateRequest(b.Bytes)
	if err != nil {
		return nil, err
	}
	if err := req.CheckSignature(); err != nil {
		return nil, fmt.Errorf("certificate request: %w", err)
	}
	return req, nil
}

// RenewDue reports whether cert has used two thirds of its lifetime.
func RenewDue(cert *x509.Certificate, now time.Time) bool {
	life := cert.NotAfter.Sub(cert.NotBefore)
	return now.After(cert.NotBefore.Add(life * 2 / 3))
}

// EncodeCert is cert as PEM.
func EncodeCert(cert *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

// ParseCert parses the first certificate in PEM data.
func ParseCert(data []byte) (*x509.Certificate, error) {
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("no PEM certificate")
	}
	return x509.ParseCertificate(b.Bytes)
}

// EncodeKey is key as PKCS #8 PEM.
func EncodeKey(key *mldsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// ParseKey parses an ML-DSA PKCS #8 PEM key.
func ParseKey(data []byte) (*mldsa.PrivateKey, error) {
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "PRIVATE KEY" {
		return nil, errors.New("no PEM private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := k.(*mldsa.PrivateKey)
	if !ok || key.PublicKey().Parameters() != Params {
		return nil, fmt.Errorf("want an %s key, not %s", Params, keyType(k))
	}
	return key, nil
}

// WriteFile writes data to path by way of a temporary file and a
// rename, so a reader never sees half of it, with mode perm.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
