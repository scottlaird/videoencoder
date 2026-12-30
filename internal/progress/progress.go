// Package progress reports what a run is doing: which videos it will
// process, which it's working on, and the tasks within each, such as
// rendition encodes or tune searches. Code that does the work reports
// events through the context; a Reporter turns them into log lines, a
// terminal UI, or nothing.
package progress

import (
	"context"
	"time"
)

// Kind is what an Event says happened.
type Kind int

const (
	// VideoQueued: the run will process Video.
	VideoQueued Kind = iota
	// VideoStarted: work on Video began.
	VideoStarted
	// VideoDone: work on Video ended, with Err if it failed.
	VideoDone
	// TaskQueued: Task, part of Video, is still to come.
	TaskQueued
	// TaskStarted: Task began.
	TaskStarted
	// TaskUpdated: Task is still running, and Detail says how far it is.
	TaskUpdated
	// TaskDone: Task ended, with Err if it failed, or Skipped if it
	// needed no work.
	TaskDone
)

// Event is one thing that happened. Tasks are named within their
// video, by a slot like "sdr/av1-1080" or a step like "posters".
type Event struct {
	Kind    Kind
	Time    time.Time
	Video   string
	Task    string
	Detail  string // the task's current state or result, for people
	Err     error
	Skipped bool
	// Batch names the ffmpeg command the task is one output of, for
	// tasks that share one; "" for a task on its own. State is how
	// that command is doing, the same for each of its tasks.
	Batch string
	State State
}

// State is how a running command is doing.
type State struct {
	// Text says so for people: "on render1 · 42% · 1:14, about 1:41
	// left", or "waiting for a worker".
	Text string
	// Waiting is true while it's queued for a cluster worker.
	Waiting bool
	// Remaining is about how long it has left; 0 if that's not known.
	Remaining time.Duration
	// FPS is the frames it has encoded per second, on average; 0 if
	// that's not known.
	FPS float64
	// Worker is the cluster worker running it, if one is, and Stalled
	// is true once the master thinks it's stuck there.
	Worker  string
	Stalled bool
}

// Reporter receives events, possibly from several goroutines at once.
type Reporter interface {
	Report(Event)
}

type ctxKey struct{}

// WithReporter returns ctx carrying r, which Report sends events to.
func WithReporter(ctx context.Context, r Reporter) context.Context {
	return context.WithValue(ctx, ctxKey{}, r)
}

// AlsoReport returns ctx reporting to r as well as to the reporter it
// already has, if any.
func AlsoReport(ctx context.Context, r Reporter) context.Context {
	if have, ok := ctx.Value(ctxKey{}).(Reporter); ok {
		r = both{have, r}
	}
	return WithReporter(ctx, r)
}

type both [2]Reporter

func (b both) Report(e Event) {
	b[0].Report(e)
	b[1].Report(e)
}

// Report sends e to ctx's reporter, if it has one, timestamping it if
// it isn't already.
func Report(ctx context.Context, e Event) {
	r, ok := ctx.Value(ctxKey{}).(Reporter)
	if !ok {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	r.Report(e)
}

// QueueVideo reports that video is to be processed.
func QueueVideo(ctx context.Context, video string) {
	Report(ctx, Event{Kind: VideoQueued, Video: video})
}

// StartVideo reports that work on video began.
func StartVideo(ctx context.Context, video string) {
	Report(ctx, Event{Kind: VideoStarted, Video: video})
}

// FinishVideo reports that work on video ended, failing if err isn't nil.
func FinishVideo(ctx context.Context, video string, err error) {
	Report(ctx, Event{Kind: VideoDone, Video: video, Err: err})
}

// QueueTask reports that task, part of video, is still to come.
func QueueTask(ctx context.Context, video, task, detail string) {
	Report(ctx, Event{Kind: TaskQueued, Video: video, Task: task, Detail: detail})
}

// StartTask reports that task began.
func StartTask(ctx context.Context, video, task, detail string) {
	Report(ctx, Event{Kind: TaskStarted, Video: video, Task: task, Detail: detail})
}

// QueueBatchTask reports that task, still to come, is one of the
// outputs of the ffmpeg command batch names.
func QueueBatchTask(ctx context.Context, video, task, batch, detail string) {
	Report(ctx, Event{Kind: TaskQueued, Video: video, Task: task, Detail: detail, Batch: batch})
}

// StartBatchTask reports that task, one output of the command batch
// names, began.
func StartBatchTask(ctx context.Context, video, task, batch, detail string) {
	Report(ctx, Event{Kind: TaskStarted, Video: video, Task: task, Detail: detail, Batch: batch})
}

// UpdateBatchTask reports how the command batch names, which task is
// an output of, is doing, with task's own detail.
func UpdateBatchTask(ctx context.Context, video, task, batch string, st State, detail string) {
	Report(ctx, Event{Kind: TaskUpdated, Video: video, Task: task, Detail: detail, Batch: batch, State: st})
}

// UpdateTask reports how far a running task has got.
func UpdateTask(ctx context.Context, video, task, detail string) {
	Report(ctx, Event{Kind: TaskUpdated, Video: video, Task: task, Detail: detail})
}

// FinishTask reports that task ended, with its result in detail, or
// failing if err isn't nil.
func FinishTask(ctx context.Context, video, task, detail string, err error) {
	Report(ctx, Event{Kind: TaskDone, Video: video, Task: task, Detail: detail, Err: err})
}

// SkipTask reports that task needed no work, and why.
func SkipTask(ctx context.Context, video, task, detail string) {
	Report(ctx, Event{Kind: TaskDone, Video: video, Task: task, Detail: detail, Skipped: true})
}
