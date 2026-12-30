package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
)

// ExecFunc runs argv, writing its stderr to stderr and reporting
// progress as ffmpeg.ExecRunner.RunProgress does.
type ExecFunc func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error

// execFFmpeg runs argv as a subprocess.
func execFFmpeg(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
	return ffmpeg.ExecRunner{Stdout: stderr, Stderr: stderr}.RunProgress(ctx, argv, total, progress)
}

// stderrTail is how much of a failed task's stderr goes to the master.
const stderrTail = 64 << 10

// tail keeps the last n bytes written to it.
type tail struct {
	mu  sync.Mutex
	n   int
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.n; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// prepared is a task with its paths mapped to this host.
type prepared struct {
	argv     []string
	then     [][]string // more commands, each a full argv
	partials []string
	sizes    []string
	scratch  string // the attempt's scratch directory, if it uses one
}

// prepare maps l's task to this host: its tool to a binary and its
// paths to mount points. It checks the inputs and makes the
// directories the task needs.
func (w *Worker) prepare(l api.Lease, devices map[string]api.Device) (*prepared, *api.Fail) {
	t := l.Task
	for kind := range t.Needs.Resources.Sessions {
		if _, ok := devices[kind]; !ok {
			return nil, &api.Fail{Class: api.FailDevice, Message: fmt.Sprintf("every %s device on this worker is out of use after failing", kind)}
		}
	}
	device := ""
	for kind, d := range devices {
		device = d.Path
		if device == "" {
			device = "default " + kind
		}
	}
	bin, ok := w.Tools[t.Tool]
	if !ok {
		return nil, &api.Fail{Class: api.FailTask, Message: fmt.Sprintf("this worker doesn't run %q", t.Tool)}
	}
	p := &prepared{}
	scratch := filepath.Join(w.scratchRoot(), "videoencoder-"+l.ID)
	usesScratch := false
	resolve := func(s string) (string, *api.Fail) {
		out, err := api.Detokenize(w.Paths, s)
		if err != nil {
			return "", &api.Fail{Class: api.FailInput, Message: err.Error()}
		}
		if strings.Contains(out, api.Scratch) {
			usesScratch = true
			out = strings.ReplaceAll(out, api.Scratch, scratch)
		}
		return out, nil
	}
	command := func(args []string) ([]string, *api.Fail) {
		argv := []string{bin}
		for _, a := range args {
			a, f := resolve(a)
			if f != nil {
				return nil, f
			}
			if strings.Contains(a, api.DevicePlaceholder) {
				if device == "" || strings.HasPrefix(device, "default ") {
					return nil, &api.Fail{Class: api.FailTask, Message: fmt.Sprintf("the task's arguments name %s, but this worker has no device path for it; set devices: in worker.yaml", api.DevicePlaceholder)}
				}
				a = strings.ReplaceAll(a, api.DevicePlaceholder, device)
			}
			argv = append(argv, a)
		}
		return argv, nil
	}
	var f *api.Fail
	if p.argv, f = command(t.Args); f != nil {
		return nil, f
	}
	for _, args := range t.Then {
		argv, f := command(args)
		if f != nil {
			return nil, f
		}
		p.then = append(p.then, argv)
	}
	for _, s := range t.Partials {
		s, f := resolve(s)
		if f != nil {
			return nil, f
		}
		p.partials = append(p.partials, s)
	}
	for _, s := range t.Sizes {
		s, f := resolve(s)
		if f != nil {
			return nil, f
		}
		p.sizes = append(p.sizes, s)
	}
	for _, in := range t.Inputs {
		path, f := resolve(in.Path)
		if f != nil {
			return nil, f
		}
		st, err := os.Stat(path)
		if err != nil {
			return nil, &api.Fail{Class: api.FailInput, Message: fmt.Sprintf("input: %v", err)}
		}
		if st.Size() != in.Size {
			return nil, &api.Fail{Class: api.FailInput, Message: fmt.Sprintf("input %s is %d bytes here, %d on the master: a different file, or a stale mount", path, st.Size(), in.Size)}
		}
	}
	for _, d := range t.Dirs {
		d, f := resolve(d)
		if f != nil {
			return nil, f
		}
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, &api.Fail{Class: api.FailTask, Message: err.Error()}
		}
	}
	if usesScratch {
		if err := os.MkdirAll(scratch, 0o755); err != nil {
			return nil, &api.Fail{Class: api.FailTask, Message: err.Error()}
		}
		p.scratch = scratch
	}
	return p, nil
}

// scratchRoot is where attempts' scratch directories go.
func (w *Worker) scratchRoot() string {
	if w.ScratchDir != "" {
		return w.ScratchDir
	}
	return os.TempDir()
}

// held is a lease this worker is running, or reporting the result of.
type held struct {
	lease   api.Lease
	devices map[string]api.Device // the device it was given, by kind
	started time.Time
	cancel  context.CancelFunc
	done    chan struct{} // closed once it has stopped and reported

	mu     sync.Mutex
	reason string // why it was stopped, if it was: a heartbeat answer or api.FailLost
}

// stop stops the task, for reason.
func (h *held) stop(reason string) {
	h.mu.Lock()
	if h.reason == "" {
		h.reason = reason
	}
	h.mu.Unlock()
	h.cancel()
}

func (h *held) stopReason() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reason
}

// start runs l in the background. It runs until it ends or is stopped,
// not just until the session does: a task carries on while the worker
// reconnects to a restarted master, which adopts it.
func (w *Worker) start(ctx context.Context, l api.Lease) {
	runCtx, cancel := context.WithCancel(ctx)
	h := &held{lease: l, started: time.Now(), cancel: cancel, done: make(chan struct{})}
	w.mu.Lock()
	h.devices = w.pickDevicesLocked(l)
	w.held[l.ID] = h
	w.changedLocked()
	w.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			w.mu.Lock()
			delete(w.held, l.ID)
			w.changedLocked()
			w.mu.Unlock()
			close(h.done)
		}()
		w.runLease(ctx, runCtx, h)
	}()
}

// runLease runs one lease to the end, heartbeating while it runs, and
// reports the result. ctx is the worker's; runCtx ends when the task
// is stopped.
func (w *Worker) runLease(ctx, runCtx context.Context, h *held) {
	l := h.lease
	log := slog.With("lease", l.ID, "task", l.Label)
	p, fail := w.prepare(l, h.devices)
	if fail != nil {
		log.Warn("Can't run the task", "class", fail.Class, "err", fail.Message)
		w.report(ctx, l.ID, "fail", fail)
		return
	}
	log.Info("Running a task", "argv", p.argv)

	var mu sync.Mutex
	var last api.Heartbeat
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		lastOK := time.Now()
		t := time.NewTicker(w.heartbeatEvery())
		defer t.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
			}
			mu.Lock()
			hb := last
			mu.Unlock()
			var reply api.HeartbeatReply
			_, err := w.Client.Do(runCtx, http.MethodPost, api.PathLeases+l.ID+"/heartbeat", hb, &reply)
			var e *api.Error
			switch {
			case err == nil && reply.Action == api.HeartbeatOK:
				lastOK = time.Now()
			case err == nil:
				log.Info("The master stopped the task", "action", reply.Action)
				h.stop(reply.Action)
				return
			case runCtx.Err() != nil:
				return
			case errors.As(err, &e) && e.Status == http.StatusConflict:
				// The master doesn't know the lease: it has restarted.
				// A hello tells it, and it adopts the task or says to
				// stop.
				w.askRehello()
			case time.Since(lastOK) > w.masterWait():
				log.Warn("No word from the master for too long; stopping the task", "err", err, "after", w.masterWait())
				h.stop(api.FailLost)
				return
			}
		}
	}()

	stderr := &tail{n: stderrTail}
	start := time.Now()
	var usage api.Usage
	var fps float64 // under mu
	execCtx := ffmpeg.WithUsage(runCtx, func(u ffmpeg.Usage) {
		usage.CPU += u.CPU
		usage.PeakRSS = max(usage.PeakRSS, u.PeakRSS)
	})
	err := w.exec()(execCtx, p.argv, l.Task.Total, func(pr ffmpeg.Progress) {
		mu.Lock()
		last = api.Heartbeat{Encoded: pr.Encoded, Total: pr.Total, Elapsed: pr.Elapsed, Frames: pr.Frames}
		if v := pr.FPS(); v > 0 {
			fps = v
		}
		mu.Unlock()
	}, stderr)
	for i, argv := range p.then {
		if err != nil || runCtx.Err() != nil {
			break
		}
		mu.Lock()
		last = api.Heartbeat{Step: i + 1, Encoded: last.Total, Total: last.Total, Elapsed: time.Since(start)}
		mu.Unlock()
		log.Info("Running the task's next command", "argv", argv)
		err = w.exec()(execCtx, argv, 0, func(pr ffmpeg.Progress) {
			mu.Lock()
			last.Elapsed = time.Since(start)
			mu.Unlock()
		}, stderr)
	}
	var sizes []int64
	for _, path := range p.sizes {
		if err != nil {
			break
		}
		var st os.FileInfo
		if st, err = os.Stat(path); err == nil {
			sizes = append(sizes, st.Size())
		}
	}
	if p.scratch != "" {
		// Before the result goes, so nothing is left once it has.
		os.RemoveAll(p.scratch)
	}
	reason := h.stopReason()
	h.cancel()
	<-hbDone
	elapsed := time.Since(start)

	if err == nil && reason == "" {
		mu.Lock()
		fps := math.Round(fps*10) / 10
		mu.Unlock()
		attrs := []any{"elapsed", elapsed.Round(time.Second)}
		if fps > 0 {
			attrs = append(attrs, "fps", fps)
		}
		log.Info("Task done", append(attrs, "cpu", usage.CPU.Round(time.Second), "peak_rss_mb", usage.PeakRSS>>20)...)
		w.report(ctx, l.ID, "complete", api.Complete{Elapsed: elapsed, Sizes: sizes, FPS: fps, Usage: usage})
		return
	}
	for _, path := range p.partials {
		os.RemoveAll(path)
	}
	if reason == api.HeartbeatLost {
		return // the master isn't waiting for this attempt
	}
	if ctx.Err() != nil {
		return // the worker is stopping; the lease will expire
	}
	f := api.Fail{Class: api.FailTask, Stderr: stderr.String(), Elapsed: elapsed, Exit: -1, Usage: usage}
	switch reason {
	case api.HeartbeatCancel:
		f.Class, f.Message = api.FailCancelled, "cancelled"
	case api.FailLost:
		f.Class, f.Message = api.FailLost, "lost the master"
	default:
		f.Message = err.Error()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			f.Exit = ee.ExitCode()
		}
		if len(h.devices) > 0 && deviceFailure(f.Stderr) {
			f.Class = api.FailDevice
			w.mu.Lock()
			for _, d := range h.devices {
				w.quarantineLocked(d)
			}
			w.mu.Unlock()
		}
	}
	log.Warn("Task failed", "class", f.Class, "err", f.Message)
	w.report(ctx, l.ID, "fail", f)
}

// report sends a lease's result. It retries network errors and 503s,
// and a master that doesn't know the lease (after a restart, until a
// hello tells it), for up to the master wait: long enough to ride out
// a master restart.
func (w *Worker) report(ctx context.Context, lease, what string, body any) {
	deadline := time.Now().Add(w.masterWait())
	b := api.Backoff{Min: time.Second, Max: 30 * time.Second}
	for {
		_, err := w.Client.Do(ctx, http.MethodPost, api.PathLeases+lease+"/"+what, body, nil)
		if err == nil || ctx.Err() != nil {
			return
		}
		var e *api.Error
		unknown := errors.As(err, &e) && e.Status == http.StatusConflict
		if unknown {
			w.askRehello()
			b.Max = 5 * time.Second
		}
		if !api.Retryable(err) && !unknown || time.Now().After(deadline) {
			slog.Warn("Couldn't report a task's result", "lease", lease, "result", what, "err", err)
			return
		}
		if api.Sleep(ctx, b.Next()) != nil {
			return
		}
	}
}

func (w *Worker) masterWait() time.Duration {
	if w.MasterWait > 0 {
		return w.MasterWait
	}
	return api.MasterWait
}

func (w *Worker) heartbeatEvery() time.Duration {
	if w.HeartbeatEvery > 0 {
		return w.HeartbeatEvery
	}
	return api.HeartbeatEvery
}

func (w *Worker) exec() ExecFunc {
	if w.Exec != nil {
		return w.Exec
	}
	return execFFmpeg
}
