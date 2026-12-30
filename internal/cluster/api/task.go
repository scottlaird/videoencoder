package api

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/config"
)

// Lease paths, under PathLeases: {id}/heartbeat, {id}/complete and
// {id}/fail.
const PathLeases = "/v1/worker/leases/"

// LeaseTTL is how long a lease lasts without a heartbeat, before the
// master gives the task to another worker.
const LeaseTTL = 60 * time.Second

// HeartbeatEvery is how often a worker heartbeats each lease.
const HeartbeatEvery = 5 * time.Second

// MasterWait is how long a worker carries on with a task while it
// can't reach the master, so the task survives a master restart. A
// partitioned worker may run a task the master has given to another
// in the meantime; whichever finishes first wins.
const MasterWait = 10 * time.Minute

// Task is one tool invocation for a worker to run. Its arguments name
// files by logical root, as {{root:NAME}}, which the worker replaces
// with its own mount point for NAME.
type Task struct {
	// Tool is what to run: "ffmpeg". The worker maps it to its own
	// binary, so the master can't make a worker run anything else.
	Tool string   `json:"tool"`
	Args []string `json:"args"` // after the tool name
	// Then are more commands of the same tool, each run once the one
	// before it succeeds, on the same worker: a tune trial's encode and
	// then its scoring, so the encode never leaves the worker.
	Then [][]string `json:"then,omitempty"`
	// Sizes are files whose sizes the worker reports when the task
	// succeeds, measured after its last command, in Complete.Sizes.
	Sizes []string `json:"sizes,omitempty"`
	// Total is the input's duration, for progress; 0 if unknown.
	Total time.Duration `json:"total,omitempty"`
	// Inputs are checked before the tool starts, so a wrong mount or a
	// changed source fails fast instead of encoding the wrong file.
	Inputs []Input `json:"inputs,omitempty"`
	// Dirs are created before the tool starts, such as an image
	// sequence's partial directory.
	Dirs []string `json:"dirs,omitempty"`
	// Partials are what the tool writes; the worker deletes them if it
	// fails or is stopped.
	Partials []string `json:"partials,omitempty"`
	// Needs are the encoders and resources it needs.
	Needs Needs `json:"needs"`
	// Work estimates how long it takes a typical 16-thread worker, in
	// seconds, by encoder family ("x265", "hw-qsv", ...) and "decode".
	// The master learns each worker's speed against it. Empty if
	// unknown.
	Work map[string]float64 `json:"work,omitempty"`
}

// Input is a file a task reads, and its size when it was planned.
type Input struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// Roots are the logical roots t's paths use.
func (t *Task) Roots() []string {
	seen := map[string]bool{}
	scan := func(s string) {
		for _, m := range rootToken.FindAllStringSubmatch(s, -1) {
			seen[m[1]] = true
		}
	}
	for _, a := range t.Args {
		scan(a)
	}
	for _, cmd := range t.Then {
		for _, a := range cmd {
			scan(a)
		}
	}
	for _, s := range t.Sizes {
		scan(s)
	}
	for _, in := range t.Inputs {
		scan(in.Path)
	}
	for _, d := range t.Dirs {
		scan(d)
	}
	for _, p := range t.Partials {
		scan(p)
	}
	return slices.Sorted(maps.Keys(seen))
}

// Lease is a task handed to one worker. ID names this attempt: it's
// in the partial file names, so two attempts never share a file.
type Lease struct {
	ID string `json:"id"`
	// Key identifies the task by what it does, so a restarted master
	// can match a lease it never issued to the task it wants.
	Key   string `json:"key"`
	Label string `json:"label"` // for people: "20261101-foo sdr/av1-1080 +3"
	Task  Task   `json:"task"`
}

// Key is a digest of what t does, before its attempt is filled in.
func (t *Task) Key() string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	enc.Encode(t.Tool)
	enc.Encode(t.Args)
	enc.Encode(t.Inputs)
	enc.Encode(t.Dirs)
	enc.Encode(t.Partials)
	// Only when set, so the keys of single commands stay the same.
	if len(t.Then) > 0 || len(t.Sizes) > 0 {
		enc.Encode(t.Then)
		enc.Encode(t.Sizes)
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// Heartbeat reports a running lease's progress.
type Heartbeat struct {
	// Step is which of the task's commands is running: 0 for Args, 1
	// for Then[0], and so on. Encoded and Total are the first's.
	Step    int           `json:"step,omitempty"`
	Encoded time.Duration `json:"encoded"`
	Total   time.Duration `json:"total"`
	Elapsed time.Duration `json:"elapsed"`
	// Frames is how many frames the first command has written; 0 once a
	// later one runs. A master from before it existed refuses it.
	Frames int64 `json:"frames,omitempty"`
	// Worker is the worker running the task, which the master fills
	// in for whoever is following it; "" means it's waiting for one.
	// Workers leave it empty.
	Worker string `json:"worker,omitempty"`
	// Stalled is how long the task has gone without encoding anything
	// more, once that's long enough to look stuck; see StallAfter. The
	// master fills it in, too.
	Stalled time.Duration `json:"stalled,omitempty"`
}

// StallAfter is how long a task may go without encoding anything more
// before the master calls it stalled. It's long because ffmpeg says
// nothing while it finishes a file: moving a big MP4's index to the
// front means rewriting the whole file, which takes minutes over a
// network.
const StallAfter = 15 * time.Minute

// Heartbeat answers.
const (
	HeartbeatOK     = "ok"
	HeartbeatCancel = "cancel" // stop, and report failure class "cancelled"
	HeartbeatLost   = "lost"   // the lease went to another worker: stop, and report nothing
)

// HeartbeatReply tells the worker whether to carry on.
type HeartbeatReply struct {
	Action string `json:"action"`
}

// Complete reports a lease that finished.
type Complete struct {
	Elapsed time.Duration `json:"elapsed"`
	// Sizes are the sizes of the task's Sizes, in order.
	Sizes []int64 `json:"sizes,omitempty"`
	// FPS is the first command's average speed in frames per second; 0
	// if it isn't known.
	FPS float64 `json:"fps,omitempty"`
	Usage
}

// Usage is what a task's process used, as far as the worker could
// tell.
type Usage struct {
	CPU     time.Duration `json:"cpu,omitempty"`      // user plus system time
	PeakRSS int64         `json:"peak_rss,omitempty"` // bytes
}

// Failure classes.
const (
	FailTask      = "task"      // the tool failed; retry elsewhere, then give up
	FailInput     = "input"     // an input is missing or changed: a bad mount
	FailCancelled = "cancelled" // stopped because the master said cancel
	FailLost      = "lost"      // stopped after MasterWait without the master
	// FailDevice is a hardware encoder that failed to start or broke:
	// the worker takes the device out of use for a while, and the task
	// goes elsewhere without counting as a failure.
	FailDevice = "device"
)

// Fail reports a lease that failed.
type Fail struct {
	Class   string        `json:"class"`
	Message string        `json:"message"`
	Exit    int           `json:"exit"`
	Stderr  string        `json:"stderr"` // the last 64 KiB
	Elapsed time.Duration `json:"elapsed"`
	Usage
}

// Attempt is the placeholder for a lease's attempt name in a task's
// arguments and paths; the master replaces it when it leases the task.
const Attempt = "{{attempt}}"

// Scratch is the placeholder for a directory private to one attempt,
// on the worker's own disk, which the worker makes before the task
// starts and removes once it ends: for files that never need to leave
// the worker, such as a tune trial's encode.
const Scratch = "{{scratch}}"

var rootToken = regexp.MustCompile(`\{\{root:([a-z][a-z0-9_-]*)\}\}`)

func token(root string) string { return "{{root:" + root + "}}" }

// pathChar reports whether c can be part of a path component, so a
// root's mount point found next to one is part of a longer path.
func pathChar(c byte) bool {
	return c == '.' || c == '_' || c == '-' || c == '/' || c == '\\' ||
		c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// Tokenize replaces every mount point in s, as paths maps them, with
// its root's token. Inside an argument like a filter graph, a mount
// point counts only where it starts a path and is followed by "/" or
// the end of the path.
func Tokenize(paths config.Paths, s string) string {
	type root struct{ name, dir string }
	var roots []root
	for name, dir := range paths {
		roots = append(roots, root{name, strings.TrimSuffix(dir, "/")})
	}
	// The deepest first, so a tree mounted inside another is named by
	// its own root.
	slices.SortFunc(roots, func(a, b root) int { return cmp.Compare(len(b.dir), len(a.dir)) })
	var b strings.Builder
	for i := 0; i < len(s); {
		matched := false
		if i == 0 || !pathChar(s[i-1]) {
			for _, r := range roots {
				end := i + len(r.dir)
				if r.dir == "" || !strings.HasPrefix(s[i:], r.dir) {
					continue
				}
				if end < len(s) && s[end] != '/' && pathChar(s[end]) {
					continue
				}
				b.WriteString(token(r.name))
				i, matched = end, true
				break
			}
		}
		if !matched {
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

// Detokenize replaces each root token in s with paths' mount point.
func Detokenize(paths config.Paths, s string) (string, error) {
	var err error
	out := rootToken.ReplaceAllStringFunc(s, func(t string) string {
		name := rootToken.FindStringSubmatch(t)[1]
		dir, ok := paths[name]
		if !ok {
			if err == nil {
				err = fmt.Errorf("no directory for logical root %q in this host's paths:", name)
			}
			return t
		}
		return strings.TrimSuffix(dir, "/")
	})
	return out, err
}
