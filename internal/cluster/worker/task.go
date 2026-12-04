package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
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
	partials []string
}

// prepare maps l's task to this host: its tool to a binary and its
// paths to mount points. It checks the inputs and makes the
// directories the task needs.
func (w *Worker) prepare(l api.Lease) (*prepared, *api.Fail) {
	t := l.Task
	bin, ok := w.Tools[t.Tool]
	if !ok {
		return nil, &api.Fail{Class: api.FailTask, Message: fmt.Sprintf("this worker doesn't run %q", t.Tool)}
	}
	p := &prepared{argv: []string{bin}}
	resolve := func(s string) (string, *api.Fail) {
		out, err := api.Detokenize(w.Paths, s)
		if err != nil {
			return "", &api.Fail{Class: api.FailInput, Message: err.Error()}
		}
		return out, nil
	}
	for _, a := range t.Args {
		a, f := resolve(a)
		if f != nil {
			return nil, f
		}
		p.argv = append(p.argv, a)
	}
	for _, s := range t.Partials {
		s, f := resolve(s)
		if f != nil {
			return nil, f
		}
		p.partials = append(p.partials, s)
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
	return p, nil
}

// runLease runs one lease to the end, heartbeating while it runs, and
// reports the result.
func (w *Worker) runLease(ctx context.Context, l api.Lease) {
	start := time.Now()
	log := slog.With("lease", l.ID, "task", l.Label)
	p, fail := w.prepare(l)
	if fail != nil {
		log.Warn("Can't run the task", "class", fail.Class, "err", fail.Message)
		w.report(ctx, l.ID, "fail", fail)
		return
	}
	log.Info("Running a task", "argv", p.argv)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var last api.Heartbeat
	stopReason := "" // why the task was stopped, if it was: a heartbeat answer or api.FailLost
	setStop := func(reason string) {
		mu.Lock()
		if stopReason == "" {
			stopReason = reason
		}
		mu.Unlock()
		cancel()
	}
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
			switch {
			case err == nil && reply.Action == api.HeartbeatOK:
				lastOK = time.Now()
			case err == nil:
				log.Info("The master stopped the task", "action", reply.Action)
				setStop(reply.Action)
				return
			case runCtx.Err() != nil:
				return
			default:
				var e *api.Error
				if errors.As(err, &e) && e.Status == http.StatusConflict {
					setStop(api.HeartbeatLost)
					return
				}
				if time.Since(lastOK) > api.LeaseTTL {
					log.Warn("No heartbeat for the lease's lifetime; stopping, since the master has given the task to another worker", "err", err)
					setStop(api.FailLost)
					return
				}
			}
		}
	}()

	stderr := &tail{n: stderrTail}
	err := w.exec()(runCtx, p.argv, l.Task.Total, func(pr ffmpeg.Progress) {
		mu.Lock()
		last = api.Heartbeat{Encoded: pr.Encoded, Total: pr.Total, Elapsed: pr.Elapsed}
		mu.Unlock()
	}, stderr)
	cancel()
	<-hbDone
	elapsed := time.Since(start)

	mu.Lock()
	reason := stopReason
	mu.Unlock()
	if err == nil && reason == "" {
		log.Info("Task done", "elapsed", elapsed.Round(time.Second))
		w.report(ctx, l.ID, "complete", api.Complete{Elapsed: elapsed})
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
	f := api.Fail{Class: api.FailTask, Stderr: stderr.String(), Elapsed: elapsed, Exit: -1}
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
	}
	log.Warn("Task failed", "class", f.Class, "err", f.Message)
	w.report(ctx, l.ID, "fail", f)
}

// report sends a lease's result, retrying network errors and 503s for
// up to reportFor: long enough to ride out a master restart.
func (w *Worker) report(ctx context.Context, lease, what string, body any) {
	deadline := time.Now().Add(reportFor)
	b := api.Backoff{Min: time.Second, Max: 30 * time.Second}
	for {
		_, err := w.Client.Do(ctx, http.MethodPost, api.PathLeases+lease+"/"+what, body, nil)
		if err == nil || ctx.Err() != nil {
			return
		}
		if !api.Retryable(err) || time.Now().After(deadline) {
			slog.Warn("Couldn't report a task's result", "lease", lease, "result", what, "err", err)
			return
		}
		if api.Sleep(ctx, b.Next()) != nil {
			return
		}
	}
}

// reportFor is how long a worker keeps trying to report a result.
const reportFor = 10 * time.Minute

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
