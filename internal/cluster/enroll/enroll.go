// Package enroll adds a host to the cluster over one ssh session.
//
// The master runs "videoencoder cluster join --stdio" on the host over
// ssh. Join makes the host's key, if it has none, and sends a
// certificate request with what it knows about the host. The master
// signs it, records it and sends back a bundle: the certificate, the
// CA certificate and the master's address. Join saves them and exits.
// The host's private key never leaves the host, and the master needs
// no listening endpoint for enrollment: only someone with a shell on
// the master can add hosts.
//
// Messages are JSON, one per line, so a stray line of output from a
// login script is easy to skip over.
package enroll

import (
	"bufio"
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/conf"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
)

// Version is the enrollment protocol's version.
const Version = 1

// Message is one line of the exchange. Type says which fields are set.
type Message struct {
	Type    string `json:"type"` // "request", "bundle", "done" or "error"
	Version int    `json:"version"`

	// request
	Role    string            `json:"role,omitempty"`
	Name    string            `json:"name,omitempty"`
	Request string            `json:"request,omitempty"` // PEM certificate request
	Facts   map[string]string `json:"facts,omitempty"`

	// bundle
	Cert   string `json:"cert,omitempty"`
	CA     string `json:"ca,omitempty"`
	Master string `json:"master,omitempty"`

	// error
	Message string `json:"message,omitempty"`
}

// marker starts every protocol line, so join's messages can be told
// from anything else the remote shell prints.
const marker = "videoencoder-enroll "

func send(w io.Writer, m Message) error {
	m.Version = Version
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s%s\n", marker, data)
	return err
}

// receive reads lines until a protocol message, skipping others.
func receive(r *bufio.Reader) (Message, error) {
	for {
		line, err := r.ReadString('\n')
		if rest, ok := strings.CutPrefix(line, marker); ok {
			var m Message
			if jerr := json.Unmarshal([]byte(rest), &m); jerr != nil {
				return m, fmt.Errorf("bad enrollment message: %w", jerr)
			}
			if m.Version != Version {
				return m, fmt.Errorf("enrollment protocol version %d, want %d: update videoencoder on both hosts", m.Version, Version)
			}
			if m.Type == "error" {
				return m, errors.New(m.Message)
			}
			return m, nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return Message{}, errors.New("the other side closed the connection before finishing")
			}
			return Message{}, err
		}
	}
}

// Join is the host's side. It makes or reuses the key in dir, sends a
// request for role and name to out, waits for the bundle on in, and
// saves it in dir: the certificate and CA, and the master's address in
// the role's config file in confDir, if that file doesn't exist yet.
func Join(dir, confDir, role, name string, in io.Reader, out io.Writer) error {
	id := pki.Identity{Role: role, Name: name}
	if err := id.Validate(); err != nil {
		return reportErr(out, err)
	}
	key, err := pki.LoadOrMakeKey(filepath.Join(dir, pki.KeyFile))
	if err != nil {
		return reportErr(out, err)
	}
	req, err := pki.NewRequest(key, id.String())
	if err != nil {
		return reportErr(out, err)
	}
	if err := send(out, Message{Type: "request", Role: role, Name: name, Request: string(req), Facts: Facts()}); err != nil {
		return err
	}
	b, err := receive(bufio.NewReader(in))
	if err != nil {
		return err
	}
	if b.Type != "bundle" {
		return reportErr(out, fmt.Errorf("expected a bundle, got %q", b.Type))
	}
	if err := saveBundle(dir, confDir, role, b, key.Public()); err != nil {
		return reportErr(out, err)
	}
	return send(out, Message{Type: "done"})
}

func reportErr(out io.Writer, err error) error {
	send(out, Message{Type: "error", Message: err.Error()})
	return err
}

func saveBundle(dir, confDir, role string, b Message, pub crypto.PublicKey) error {
	cert, err := pki.ParseCert([]byte(b.Cert))
	if err != nil {
		return fmt.Errorf("bundle certificate: %w", err)
	}
	ca, err := pki.ParseCert([]byte(b.CA))
	if err != nil {
		return fmt.Errorf("bundle CA: %w", err)
	}
	if !ca.IsCA {
		return errors.New("bundle CA isn't a CA certificate")
	}
	if err := cert.CheckSignatureFrom(ca); err != nil {
		return fmt.Errorf("bundle certificate isn't signed by its CA: %w", err)
	}
	type equaler interface{ Equal(crypto.PublicKey) bool }
	if k, ok := cert.PublicKey.(equaler); !ok || !k.Equal(pub) {
		return errors.New("bundle certificate is for a different key")
	}
	if _, err := conf.MasterURL(b.Master); err != nil {
		return err
	}
	if err := pki.WriteFile(filepath.Join(dir, pki.CACertFile), pki.EncodeCert(ca), 0o644); err != nil {
		return err
	}
	if err := pki.WriteFile(filepath.Join(dir, pki.RoleCertFile(role)), pki.EncodeCert(cert), 0o644); err != nil {
		return err
	}
	file := conf.ClientFile
	if role == pki.RoleWorker {
		file = conf.WorkerFile
	}
	path := filepath.Join(confDir, file)
	if conf.Exists(path) {
		return nil
	}
	starter := fmt.Sprintf("# Written by videoencoder cluster join on %s.\nmaster: %s\n", time.Now().Format(time.DateOnly), b.Master)
	if role == pki.RoleWorker {
		starter += "# cost: 1.0       # higher makes the master use this host less eagerly\n"
	}
	return pki.WriteFile(path, []byte(starter), 0o644)
}

// Authority is the master's side: what it needs to sign requests.
type Authority struct {
	CA       *pki.CA
	Registry *pki.Registry
	Master   string // the address written into bundles
}

// Enroll is the master's side. It reads the host's request from
// fromHost, signs it for the identity the master chose, records it,
// and sends the bundle to toHost. It returns the host's request, for
// its facts.
func (a *Authority) Enroll(id pki.Identity, toHost io.Writer, fromHost io.Reader) (Message, error) {
	r := bufio.NewReader(fromHost)
	m, err := receive(r)
	if err != nil {
		return m, err
	}
	if m.Type != "request" {
		return m, reportErr(toHost, fmt.Errorf("expected a request, got %q", m.Type))
	}
	if m.Role != id.Role || m.Name != id.Name {
		return m, reportErr(toHost, fmt.Errorf("host asked to join as %s/%s, not %s", m.Role, m.Name, id))
	}
	req, err := pki.ParseRequest([]byte(m.Request))
	if err != nil {
		return m, reportErr(toHost, err)
	}
	cert, err := a.CA.Sign(pki.Issue{ID: id, Public: req.PublicKey}, time.Now())
	if err != nil {
		return m, reportErr(toHost, err)
	}
	if err := a.Registry.Add(cert, m.Facts); err != nil {
		return m, reportErr(toHost, err)
	}
	if err := send(toHost, Message{Type: "bundle", Cert: string(pki.EncodeCert(cert)), CA: string(pki.EncodeCert(a.CA.Cert)), Master: a.Master}); err != nil {
		return m, err
	}
	done, err := receive(r)
	if err != nil {
		return m, fmt.Errorf("signed %s (serial %s), but the host didn't save it: %w", id, pki.SerialText(cert), err)
	}
	if done.Type != "done" {
		return m, fmt.Errorf("expected done, got %q", done.Type)
	}
	return m, nil
}

// SSH runs Enroll against host by running join there over ssh. ssh is
// the ssh command and its options ("ssh" by default), so any agent or
// key setup the user has works; remote is the videoencoder binary on
// the host.
func (a *Authority) SSH(ctx context.Context, ssh []string, host, remote string, id pki.Identity, stderr io.Writer) (Message, error) {
	if len(ssh) == 0 {
		ssh = []string{"ssh"}
	}
	argv := append(append([]string{}, ssh...), host, "--",
		shellQuote(remote), "cluster", "join", "--stdio", "--role", shellQuote(id.Role), "--name", shellQuote(id.Name))
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stderr = stderr
	toHost, err := cmd.StdinPipe()
	if err != nil {
		return Message{}, err
	}
	fromHost, err := cmd.StdoutPipe()
	if err != nil {
		return Message{}, err
	}
	if err := cmd.Start(); err != nil {
		return Message{}, fmt.Errorf("running %s: %w", argv[0], err)
	}
	m, err := a.Enroll(id, toHost, fromHost)
	toHost.Close()
	if werr := cmd.Wait(); err == nil && werr != nil {
		err = fmt.Errorf("ssh %s: %w", host, werr)
	}
	return m, err
}

// shellQuote quotes s for the remote shell ssh hands the command to.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Facts is what a host reports about itself when it joins, for the
// registry and for "cluster list".
func Facts() map[string]string {
	f := map[string]string{
		"os":   runtime.GOOS,
		"arch": runtime.GOARCH,
		"cpus": strconv.Itoa(runtime.NumCPU()),
	}
	if h, err := os.Hostname(); err == nil {
		f["hostname"] = h
	}
	if mem := memoryBytes(); mem > 0 {
		f["memory_gb"] = strconv.FormatFloat(float64(mem)/1e9, 'f', 1, 64)
	}
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-version").Output(); err == nil {
		first, _, _ := strings.Cut(string(out), "\n")
		if v := strings.Fields(strings.TrimPrefix(first, "ffmpeg version ")); len(v) > 0 {
			f["ffmpeg"] = v[0]
		}
	}
	return f
}

func memoryBytes() uint64 {
	switch runtime.GOOS {
	case "linux":
		data, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return 0
		}
		for _, line := range strings.Split(string(data), "\n") {
			if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
				kb, _ := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
				return kb * 1024
			}
		}
	case "darwin":
		out, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
		if err == nil {
			n, _ := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
			return n
		}
	}
	return 0
}
