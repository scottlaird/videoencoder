package progress

import (
	"context"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"
)

// EncodeLog logs a line for each ffmpeg command that starts on a
// worker, stalls, goes back to the queue or ends, and for each video
// that ends having had something encoded, or fails.
//
// Lines have their event's time, not the time they're logged, so
// following a run that's well under way shows when things happened.
// An event reported again, as when a watcher reconnects, is logged
// once.
type EncodeLog struct {
	// Logger defaults to slog.Default(). Its handler must use the
	// record's time, which slog's own default handler doesn't.
	Logger *slog.Logger

	mu      sync.Mutex
	batches map[batchKey]*batchLog
	of      map[batchKey]*batchLog // by video and task
	encoded map[string]bool        // videos with a finished encode
	logged  map[lineKey]bool
	t       Tracker
}

// batchKey is a video, and a batch or task within it.
type batchKey struct{ video, id string }

type lineKey struct {
	batchKey
	msg  string
	time int64
}

type batchLog struct {
	batchKey
	outputs []string
	worker  string
	started time.Time // on worker
	fps     float64   // last reported there
	stalled bool
	ended   bool
}

func (l *EncodeLog) Report(e Event) {
	l.t.Apply(e)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logged == nil {
		l.batches, l.of = map[batchKey]*batchLog{}, map[batchKey]*batchLog{}
		l.encoded, l.logged = map[string]bool{}, map[lineKey]bool{}
	}
	if e.Kind == VideoDone {
		l.videoDone(e)
		return
	}
	b := l.batch(e)
	if b == nil {
		return
	}
	switch e.Kind {
	case TaskStarted:
		b.worker, b.started, b.fps, b.stalled, b.ended = "", time.Time{}, 0, false, false
	case TaskUpdated:
		if !b.ended {
			l.updated(b, e)
		}
	case TaskDone:
		if b.ended {
			return // another output of a command already logged
		}
		b.ended = true
		attrs := b.attrs()
		if !b.started.IsZero() {
			attrs = append(attrs, "elapsed", e.Time.Sub(b.started).Round(time.Second))
		}
		if b.fps > 0 {
			attrs = append(attrs, "fps", math.Round(b.fps*10)/10)
		}
		if e.Err != nil {
			l.log(e, b.batchKey, slog.LevelError, "Encode failed", append(attrs, "err", e.Err)...)
			return
		}
		l.encoded[e.Video] = true
		l.log(e, b.batchKey, slog.LevelInfo, "Encode done", attrs...)
	}
}

// updated logs what changed in b's state, if anything.
func (l *EncodeLog) updated(b *batchLog, e Event) {
	if was := b.worker; e.State.Worker != was {
		if was != "" {
			l.log(e, b.batchKey, slog.LevelWarn, "Encode stopped, to run again", b.attrs()...)
		}
		b.worker, b.started, b.fps, b.stalled = e.State.Worker, e.Time, 0, false
		if b.worker != "" {
			l.log(e, b.batchKey, slog.LevelInfo, "Encode started", b.attrs()...)
		}
	}
	if e.State.FPS > 0 {
		b.fps = e.State.FPS
	}
	if e.State.Stalled != b.stalled {
		b.stalled = e.State.Stalled
		if b.stalled {
			l.log(e, b.batchKey, slog.LevelWarn, "Encode stalled", b.attrs()...)
		} else {
			l.log(e, b.batchKey, slog.LevelInfo, "Encode moving again", b.attrs()...)
		}
	}
}

func (l *EncodeLog) videoDone(e Event) {
	key := batchKey{video: e.Video}
	finished, total := Counts(l.t.Snapshot())
	switch {
	case e.Err != nil:
		l.log(e, key, slog.LevelError, "Video failed", "video", e.Video, "finished", finished, "of", total, "err", e.Err)
	case l.encoded[e.Video]:
		l.log(e, key, slog.LevelInfo, "Video done", "video", e.Video, "finished", finished, "of", total)
	}
}

// batch is the command e's task is an output of, nil if it isn't one.
// Only the events that queue, start and update a task name its batch.
func (l *EncodeLog) batch(e Event) *batchLog {
	task := batchKey{e.Video, e.Task}
	if e.Batch == "" {
		return l.of[task]
	}
	key := batchKey{e.Video, e.Batch}
	b := l.batches[key]
	if b == nil {
		b = &batchLog{batchKey: key}
		l.batches[key] = b
	}
	if l.of[task] != b {
		l.of[task] = b
		b.outputs = append(b.outputs, e.Task)
	}
	return b
}

func (b *batchLog) attrs() []any {
	attrs := []any{"video", b.video, "outputs", strings.Join(b.outputs, ",")}
	if b.worker != "" {
		attrs = append(attrs, "worker", b.worker)
	}
	return attrs
}

func (l *EncodeLog) log(e Event, key batchKey, level slog.Level, msg string, attrs ...any) {
	line := lineKey{key, msg, e.Time.UnixNano()}
	if l.logged[line] {
		return
	}
	l.logged[line] = true
	log := l.Logger
	if log == nil {
		log = slog.Default()
	}
	ctx := context.Background()
	if !log.Enabled(ctx, level) {
		return
	}
	r := slog.NewRecord(e.Time, level, msg, 0)
	r.Add(attrs...)
	log.Handler().Handle(ctx, r)
}
