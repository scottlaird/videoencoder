package progress

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
)

func TestEncodeLog(t *testing.T) {
	var buf bytes.Buffer
	l := &EncodeLog{Logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.String("t", a.Value.Time().Sub(at(0)).String())
			}
			return a
		},
	}))}
	update := func(sec int, video, task, batch string, st State) Event {
		return Event{Kind: TaskUpdated, Video: video, Task: task, Batch: batch, State: st, Time: at(sec)}
	}
	waiting := State{Waiting: true}
	on := func(w string) State { return State{Worker: w} }
	events := []Event{
		{Kind: VideoStarted, Video: "a", Time: at(0)},
		{Kind: TaskQueued, Video: "a", Task: "hd", Batch: "hd", Time: at(0)},
		{Kind: TaskQueued, Video: "a", Task: "sd", Batch: "hd", Time: at(0)},
		{Kind: TaskStarted, Video: "a", Task: "hd", Batch: "hd", Time: at(0)},
		{Kind: TaskStarted, Video: "a", Task: "sd", Batch: "hd", Time: at(0)},
		update(1, "a", "hd", "hd", waiting),
		update(1, "a", "sd", "hd", waiting),
		update(10, "a", "hd", "hd", on("render1")),
		update(10, "a", "sd", "hd", on("render1")),
		update(15, "a", "hd", "hd", State{Worker: "render1", FPS: 10}),
		update(20, "a", "hd", "hd", State{Worker: "render1", Stalled: true}),
		update(30, "a", "hd", "hd", waiting),
		update(40, "a", "hd", "hd", on("render2")),
		update(50, "a", "hd", "hd", State{Worker: "render2", FPS: 67.94}),
		// Not an ffmpeg command's output.
		{Kind: TaskStarted, Video: "a", Task: "posters", Time: at(40)},
		{Kind: TaskDone, Video: "a", Task: "posters", Time: at(41)},
		{Kind: TaskDone, Video: "a", Task: "hd", Time: at(100)},
		{Kind: TaskDone, Video: "a", Task: "sd", Time: at(100)},
		{Kind: VideoDone, Video: "a", Time: at(101)},
		// Up to date: nothing to say.
		{Kind: VideoStarted, Video: "b", Time: at(0)},
		{Kind: VideoDone, Video: "b", Time: at(1)},
		{Kind: TaskStarted, Video: "c", Task: "hd", Batch: "hd", Time: at(0)},
		update(50, "c", "hd", "hd", on("render1")),
		{Kind: TaskDone, Video: "c", Task: "hd", Err: errors.New("boom"), Time: at(55)},
		{Kind: VideoDone, Video: "c", Err: errors.New("boom"), Time: at(55)},
		// The last update of each task comes after the rest when a
		// watcher joins.
		update(60, "a", "sd", "hd", on("render2")),
	}
	want := `t=10s level=INFO msg="Encode started" video=a outputs=hd,sd worker=render1
t=20s level=WARN msg="Encode stalled" video=a outputs=hd,sd worker=render1
t=30s level=WARN msg="Encode stopped, to run again" video=a outputs=hd,sd worker=render1
t=40s level=INFO msg="Encode started" video=a outputs=hd,sd worker=render2
t=1m40s level=INFO msg="Encode done" video=a outputs=hd,sd worker=render2 elapsed=1m0s fps=67.9
t=1m41s level=INFO msg="Video done" video=a finished=1 of=1
t=50s level=INFO msg="Encode started" video=c outputs=hd worker=render1
t=55s level=ERROR msg="Encode failed" video=c outputs=hd worker=render1 elapsed=5s err=boom
t=55s level=ERROR msg="Video failed" video=c finished=3 of=3 err=boom
`
	for _, e := range events {
		l.Report(e)
	}
	if got := buf.String(); got != want {
		t.Errorf("log:\n%s\nwant:\n%s", got, want)
	}
	// A watcher that reconnects hears it all again, but logs nothing new.
	buf.Reset()
	for _, e := range events {
		l.Report(e)
	}
	if got := buf.String(); got != "" {
		t.Errorf("replaying logged again:\n%s", got)
	}
}

type countReporter int

func (c *countReporter) Report(Event) { *c++ }

func TestAlsoReport(t *testing.T) {
	var a, b countReporter
	ctx := AlsoReport(WithReporter(context.Background(), &a), &b)
	StartVideo(ctx, "v")
	StartVideo(AlsoReport(context.Background(), &b), "v")
	if a != 1 || b != 2 {
		t.Errorf("reporters got %d and %d events, want 1 and 2", a, b)
	}
}
