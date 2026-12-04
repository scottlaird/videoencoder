// Package conf reads and writes the cluster's per-host config files:
// master.yaml on the master, worker.yaml on workers and client.yaml on
// clients, all in ~/.config/videoencoder/.
package conf

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

// File names, in Dir().
const (
	MasterFile = "master.yaml"
	WorkerFile = "worker.yaml"
	ClientFile = "client.yaml"
)

// DefaultPort is the master's API port.
const DefaultPort = "8443"

// Dir is $XDG_CONFIG_HOME/videoencoder, or ~/.config/videoencoder.
func Dir() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "videoencoder")
}

// Master is master.yaml.
type Master struct {
	// Address is the URL workers and clients dial, such as
	// "https://scottdesk.internal:8443". It must match a name or IP in
	// the master's certificate.
	Address string `yaml:"address"`
	// Listen is where the API listens; default ":8443".
	Listen string `yaml:"listen"`
	// Status is the read-only status page.
	Status Status `yaml:"status"`
	// State is the goal directory, a path or a logical path. The
	// default is the "state" root's goals/ if paths: maps one, so
	// another host can take over as master, and otherwise
	// ~/.local/state/videoencoder/goals.
	State string `yaml:"state"`
}

// Status configures the read-only status page.
type Status struct {
	// Listen is where it listens; default ":8480", "" turns it off.
	Listen *string `yaml:"listen"`
	// TLS serves it over HTTPS with the master's certificate.
	TLS bool `yaml:"tls"`
}

// Worker is worker.yaml.
type Worker struct {
	Master string `yaml:"master"`
	// Cost scales the master's estimates for this worker; 1 is normal,
	// 3 is reluctant.
	Cost float64 `yaml:"cost"`
	// Heartbeat is how often the worker reports while idle; default 5s.
	Heartbeat time.Duration `yaml:"heartbeat"`
	// FFmpeg is the ffmpeg binary tasks run; default "ffmpeg" on PATH.
	FFmpeg string `yaml:"ffmpeg"`
	// Threads and MemoryGB are how much of the host tasks may use at
	// once; the defaults are its CPU threads and 80% of its memory.
	Threads  float64 `yaml:"threads"`
	MemoryGB float64 `yaml:"memory_gb"`
	// Devices are its hardware encoding devices, for hosts with more
	// than one of a kind, or to set how many sessions each takes. A
	// kind of hardware encoder that works but isn't listed gets one
	// default device.
	Devices []api.Device `yaml:"devices"`
}

// Client is client.yaml.
type Client struct {
	Master string `yaml:"master"`
}

// Load reads the YAML file at path into v, rejecting unknown keys. A
// missing file is fs.ErrNotExist.
func Load(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := yaml.Load(data, v, yaml.WithKnownFields()); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// Exists reports whether path exists.
func Exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// MasterURL turns "host", "host:port" or a URL into the master's
// https URL, with the default port if none is given.
func MasterURL(addr string) (*url.URL, error) {
	if addr == "" {
		return nil, errors.New("no master address")
	}
	u, err := url.Parse(addr)
	if err != nil || u.Scheme == "" || u.Host == "" {
		u = &url.URL{Scheme: "https", Host: addr}
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("master address %q: want https", addr)
	}
	if _, _, err := net.SplitHostPort(u.Host); err != nil {
		u.Host = net.JoinHostPort(u.Host, DefaultPort)
	}
	u.Path = ""
	return u, nil
}
