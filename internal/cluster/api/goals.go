package api

import (
	"errors"
	"time"

	"github.com/scottlaird/videoencoder/internal/progress"
)

// Goal paths: PathGoals lists and submits; PathGoals+"{id}" is one
// goal, with "/events" and "/cancel" under it.
const PathGoals = "/v1/goals"

// Goal states.
const (
	GoalLive      = "live"
	GoalDone      = "done"
	GoalFailed    = "failed"
	GoalCancelled = "cancelled"
)

// GoalRequest asks the master to render videos, as videoencoder does
// locally.
type GoalRequest struct {
	// Targets are logical paths: directories of videos, sidecars, or
	// media files making one ad hoc video.
	Targets []string `json:"targets" yaml:"targets"`
	// Pipeline names the config's pipeline to run; "" is the default.
	Pipeline string `json:"pipeline,omitempty" yaml:"pipeline,omitempty"`
	Rebuild  string `json:"rebuild,omitempty" yaml:"rebuild,omitempty"`
	Only     string `json:"only,omitempty" yaml:"only,omitempty"`
	// NoPublish skips publishing after rendering.
	NoPublish bool `json:"no_publish,omitempty" yaml:"no_publish,omitempty"`
	Prune     bool `json:"prune,omitempty" yaml:"prune,omitempty"`
	// Tune tunes the videos, as videoencoder tune does, rather than
	// rendering them.
	Tune bool `json:"tune,omitempty" yaml:"tune,omitempty"`
	// Overrides are config overrides, as the command line's --to and
	// --thumbnails make them.
	Overrides map[string]any `json:"overrides,omitempty" yaml:"overrides,omitempty"`
}

// Goal is a submitted request and where it stands.
type Goal struct {
	ID          string `json:"id" yaml:"id"`
	GoalRequest `yaml:",inline"`
	By          string    `json:"by" yaml:"by"` // the client that submitted it
	Created     time.Time `json:"created" yaml:"created"`
	State       string    `json:"state" yaml:"state"`
	Error       string    `json:"error,omitempty" yaml:"error,omitempty"`
	Ended       time.Time `json:"ended,omitzero" yaml:"ended,omitempty"`
}

// GoalStatus is a goal with its videos' progress.
type GoalStatus struct {
	Goal
	Videos []Video `json:"videos"`
}

// Video is one video's progress within a goal.
type Video struct {
	Name    string    `json:"name"`
	Status  string    `json:"status"`
	Error   string    `json:"error,omitempty"`
	Started time.Time `json:"started,omitzero"`
	Ended   time.Time `json:"ended,omitzero"`
	Tasks   []VTask   `json:"tasks"`
}

// VTask is one task within a video: an output or a step.
type VTask struct {
	Name    string    `json:"name"`
	Status  string    `json:"status"`
	Detail  string    `json:"detail,omitempty"`
	Error   string    `json:"error,omitempty"`
	Started time.Time `json:"started,omitzero"`
	Ended   time.Time `json:"ended,omitzero"`
	Batch   string    `json:"batch,omitempty"`
	State   State     `json:"state,omitzero"`
}

// State is a progress.State on the wire.
type State struct {
	Text      string        `json:"text,omitempty"`
	Waiting   bool          `json:"waiting,omitempty"`
	Remaining time.Duration `json:"remaining,omitempty"`
	FPS       float64       `json:"fps,omitempty"`
	Worker    string        `json:"worker,omitempty"`
	Stalled   bool          `json:"stalled,omitempty"`
}

// Task is t as a progress.Task again.
func (t VTask) Task() progress.Task {
	pt := progress.Task{Name: t.Name, Detail: t.Detail, Started: t.Started, Ended: t.Ended, Batch: t.Batch, State: progress.State(t.State)}
	for s, name := range statusNames {
		if name == t.Status {
			pt.Status = s
		}
	}
	if t.Error != "" {
		pt.Err = errors.New(t.Error)
	}
	return pt
}

var statusNames = map[progress.Status]string{
	progress.Queued: "queued", progress.Running: "running", progress.Done: "done",
	progress.Failed: "failed", progress.Skipped: "skipped",
}

// Videos converts a tracker's snapshot.
func Videos(vs []progress.Video) []Video {
	out := []Video{}
	for _, v := range vs {
		av := Video{Name: v.Name, Status: statusNames[v.Status], Error: errString(v.Err), Started: v.Started, Ended: v.Ended, Tasks: []VTask{}}
		for _, t := range v.Tasks {
			av.Tasks = append(av.Tasks, VTask{Name: t.Name, Status: statusNames[t.Status], Detail: t.Detail, Error: errString(t.Err), Started: t.Started, Ended: t.Ended, Batch: t.Batch, State: State(t.State)})
		}
		out = append(out, av)
	}
	return out
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Event is a progress.Event on the wire.
type Event struct {
	Kind    progress.Kind `json:"kind"`
	Time    time.Time     `json:"time"`
	Video   string        `json:"video,omitempty"`
	Task    string        `json:"task,omitempty"`
	Detail  string        `json:"detail,omitempty"`
	Error   string        `json:"error,omitempty"`
	Skipped bool          `json:"skipped,omitempty"`
	Batch   string        `json:"batch,omitempty"`
	State   State         `json:"state,omitzero"`
	// Goal is set on the last event of a stream: the goal's final
	// state, once it has ended.
	Goal *Goal `json:"goal,omitempty"`
}

// EventOf converts e for the wire.
func EventOf(e progress.Event) Event {
	return Event{Kind: e.Kind, Time: e.Time, Video: e.Video, Task: e.Task, Detail: e.Detail, Error: errString(e.Err), Skipped: e.Skipped, Batch: e.Batch, State: State(e.State)}
}

// Progress is e as a progress.Event again.
func (e Event) Progress() progress.Event {
	pe := progress.Event{Kind: e.Kind, Time: e.Time, Video: e.Video, Task: e.Task, Detail: e.Detail, Skipped: e.Skipped, Batch: e.Batch, State: progress.State(e.State)}
	if e.Error != "" {
		pe.Err = errors.New(e.Error)
	}
	return pe
}

// GoalSummary is a goal in a list: how many of its videos have
// finished, and what it's working on.
type GoalSummary struct {
	Goal
	Finished int    `json:"finished"`
	Total    int    `json:"total"`
	Current  string `json:"current,omitempty"` // the videos it's on, as "a and 2 more"
}
