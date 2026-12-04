package pki

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
)

// ServerConfig is the master's TLS config. It presents the master's
// certificate from server and accepts a peer only with a certificate
// from ca, of one of the roles in accept, that registry knows and
// hasn't revoked. Which role an endpoint needs is checked per request
// with PeerIdentity.
// curves is the only key exchange either side offers: a hybrid of
// X25519 and ML-KEM-768, so a recorded session stays private even if
// one of the two is broken.
var curves = []tls.CurveID{tls.X25519MLKEM768}

func ServerConfig(server *Keypair, ca *x509.Certificate, registry *Registry, accept ...string) *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: curves,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		ClientCAs:        pool,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return server.Certificate()
		},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no client certificate")
			}
			leaf := cs.PeerCertificates[0]
			id, err := IdentityOf(leaf)
			if err != nil {
				return err
			}
			if !slices.Contains(accept, id.Role) {
				return fmt.Errorf("%s may not connect", id)
			}
			serial := SerialText(leaf)
			if !registry.Known(serial) {
				return fmt.Errorf("%s: certificate %s isn't in the registry", id, serial)
			}
			if registry.Revoked(serial) {
				return fmt.Errorf("%s: certificate %s is revoked", id, serial)
			}
			return nil
		},
	}
}

// ClientConfig is a worker's or client's TLS config. It presents the
// certificate from own and accepts the server only if its certificate
// chains to ca, matches the address dialed, and holds the master role.
func ClientConfig(own *Keypair, ca *x509.Certificate) *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: curves,
		RootCAs:          pool,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return own.Certificate()
		},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no server certificate")
			}
			id, err := IdentityOf(cs.PeerCertificates[0])
			if err != nil {
				return err
			}
			if id.Role != RoleMaster {
				return fmt.Errorf("server presented a %s certificate, not the master's", id)
			}
			return nil
		},
	}
}

// PeerIdentity is the identity of the client on a verified connection.
func PeerIdentity(cs *tls.ConnectionState) (Identity, *x509.Certificate, error) {
	if cs == nil || len(cs.PeerCertificates) == 0 {
		return Identity{}, nil, errors.New("no client certificate")
	}
	leaf := cs.PeerCertificates[0]
	id, err := IdentityOf(leaf)
	return id, leaf, err
}
