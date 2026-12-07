// Package videolock keeps two processes, on one host or several
// sharing storage, from working on the same video at once.
//
// A lock is a file next to the video's config, created exclusively and
// holding who owns it. The owner touches it every Refresh; a lock not
// touched for Stale is abandoned, as is one whose owner was on this
// host and is no longer running. File locks aren't used, since NFS
// doesn't honor them reliably, but exclusive create and rename are
// atomic on the server.
package videolock

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// Refresh is how often a held lock is touched.
	Refresh = 30 * time.Second
	// Stale is how long an untouched lock lasts before anyone may take
	// it over. It allows for clock skew between hosts.
	Stale = 3 * time.Minute
)

// Holder says who holds a lock.
type Holder struct {
	Host    string    `json:"host"`
	PID     int       `json:"pid"`
	Purpose string    `json:"purpose"` // such as "render" or "tune"
	Started time.Time `json:"started"`
	// Owner is a random token telling this holder from a later one
	// with the same host and pid.
	Owner string `json:"owner"`
	// Goal is the cluster goal holding it, if a master is; the master
	// is one process for every goal, so its pid says little.
	Goal string `json:"goal,omitempty"`
}

func (h Holder) String() string {
	if h.Goal != "" {
		return fmt.Sprintf("goal %s (%s on %s) since %s", h.Goal, h.Purpose, h.Host, h.Started.Format(time.DateTime))
	}
	return fmt.Sprintf("%s on %s (pid %d) since %s", h.Purpose, h.Host, h.PID, h.Started.Format(time.DateTime))
}

// HeldError is returned when someone else holds the lock.
type HeldError struct {
	Path   string
	Holder Holder
	Age    time.Duration // since the holder last touched it
}

func (e *HeldError) Error() string {
	if e.Holder.Goal != "" {
		// Its master is running, refreshing the lock, so removing it
		// would only let two goals work on the video at once.
		return fmt.Sprintf("%s is locked by %s; videoencoder cancel %s to stop it, or wait for it to finish",
			e.Path, e.Holder, e.Holder.Goal)
	}
	return fmt.Sprintf("%s is locked by %s; it was last refreshed %s ago (remove it if that process is gone)",
		e.Path, e.Holder, e.Age.Round(time.Second))
}

// Path is the lock file for the video name in dir.
func Path(dir, name string) string {
	return filepath.Join(dir, "."+name+".videoencoder.lock")
}

// Lock is a held lock.
type Lock struct {
	path   string
	holder Holder
	stop   chan struct{}
	done   sync.WaitGroup
}

// now and alive are replaced in tests.
var (
	now   = time.Now
	alive = func(pid int) bool {
		p, err := os.FindProcess(pid)
		if err != nil {
			return false
		}
		err = p.Signal(syscall.Signal(0))
		return err == nil || errors.Is(err, syscall.EPERM)
	}
)

// Acquire takes the lock at path for purpose, taking over an abandoned
// one, or returns a *HeldError.
func Acquire(path, purpose string) (*Lock, error) { return AcquireFor(path, purpose, "") }

// AcquireFor is Acquire for the cluster goal goal ("" for none), which
// the lock names to anyone it keeps out.
func AcquireFor(path, purpose, goal string) (*Lock, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	h := Holder{Host: host, PID: os.Getpid(), Purpose: purpose, Started: now().UTC(), Owner: token(), Goal: goal}
	data, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		err := create(path, data)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) || attempt > 0 {
			return nil, err
		}
		if err := takeOverIfAbandoned(path, host); err != nil {
			return nil, err
		}
	}
	l := &Lock{path: path, holder: h, stop: make(chan struct{})}
	l.done.Add(1)
	go l.refresh()
	return l, nil
}

func create(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// takeOverIfAbandoned removes the lock at path if its holder is gone,
// or returns a *HeldError. It renames the lock aside before removing
// it, so if two processes both judge it abandoned, only one removes
// it, and neither removes a lock the other has just made.
func takeOverIfAbandoned(path, host string) error {
	h, age, err := read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // released meanwhile
	}
	if err != nil {
		return err
	}
	gone := age > Stale || (h.Host == host && !alive(h.PID))
	if !gone {
		return &HeldError{Path: path, Holder: h, Age: age}
	}
	aside := fmt.Sprintf("%s.abandoned-%d", path, os.Getpid())
	if err := os.Rename(path, aside); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	// Check that what was moved aside is the lock that was judged.
	moved, _, err := read(aside)
	if err == nil && moved.Owner != h.Owner {
		// Someone else took it over and made a new one between the
		// read and the rename; put theirs back.
		os.Rename(aside, path)
		return &HeldError{Path: path, Holder: moved}
	}
	os.Remove(aside)
	slog.Warn("Took over an abandoned lock", "path", path, "holder", h.String(), "age", age.Round(time.Second))
	return nil
}

func read(path string) (Holder, time.Duration, error) {
	var h Holder
	st, err := os.Stat(path)
	if err != nil {
		return h, 0, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return h, 0, err
	}
	if err := json.Unmarshal(data, &h); err != nil {
		// A half-written lock from a crash is as good as abandoned once
		// it's stale, so report it with its age rather than failing.
		h = Holder{Purpose: "unreadable lock", Host: strings.TrimSpace(string(data))}
	}
	return h, now().Sub(st.ModTime()), nil
}

func (l *Lock) refresh() {
	defer l.done.Done()
	t := time.NewTicker(Refresh)
	defer t.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-t.C:
			n := now()
			if err := os.Chtimes(l.path, n, n); err != nil {
				slog.Warn("Couldn't refresh a lock", "path", l.path, "err", err)
			}
		}
	}
}

// Release stops refreshing the lock and removes it, if it's still
// this holder's.
func (l *Lock) Release() error {
	close(l.stop)
	l.done.Wait()
	h, _, err := read(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if h.Owner != l.holder.Owner {
		return fmt.Errorf("%s: lock was taken over by %s", l.path, h)
	}
	return os.Remove(l.path)
}

func token() string { return rand.Text() }
