package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/progress"
	"github.com/scottlaird/videoencoder/internal/publish"
	"github.com/scottlaird/videoencoder/internal/state"
)

// publishVideo copies r's stream, as recorded by its last render, to
// each publish.to target, and summarizes what it copied. update, if it
// isn't nil, hears how far the copying has got, about once a second:
// "1.2 GB of 4.8 GB · 112 MB/s · 3 of 20 files", after the target's
// name when there's more than one. Commands to run once are left to dl.
func publishVideo(ctx context.Context, r *config.Resolved, dl *deliveries, prune bool, update func(string)) (string, error) {
	if len(r.Publish.To) == 0 {
		return "", nil
	}
	m, err := state.Load(r.Outdir, r.Name)
	if err != nil {
		return "", err
	}
	if len(m.Stream) == 0 && m.Skipped != "" {
		return "skipped: " + m.Skipped, nil
	}
	if len(m.Stream) == 0 {
		return "", fmt.Errorf("nothing to publish: %s hasn't been rendered", r.Name)
	}
	if err := r.CheckDelivery(); err != nil {
		return "", err
	}
	var summary []string
	for _, name := range r.Publish.To {
		t := r.Publish.Targets[name]
		if t.Command != nil {
			// A command delivers however it likes; --prune is for
			// the targets videoencoder writes itself.
			c, err := newDelivery(r, name, m.Stream)
			if err != nil {
				return "", fmt.Errorf("publish target %q: %w", name, err)
			}
			if t.Command.Once {
				dl.add(c)
				summary = append(summary, name+": after the last video")
				continue
			}
			if err := c.run(ctx, r.Name); err != nil {
				return "", fmt.Errorf("publish target %q: %w", name, err)
			}
			summary = append(summary, name+": ran "+c.command)
			continue
		}
		if prune && !t.PerVideo {
			return "", fmt.Errorf("publish target %q: --prune needs {name} in its dir or prefix, so it can't delete other videos", name)
		}
		target, err := openTarget(t)
		if err != nil {
			return "", fmt.Errorf("publish target %q: %w", name, err)
		}
		var transferred func(publish.Transfer)
		if update != nil {
			transferred = func(tr publish.Transfer) {
				if len(r.Publish.To) > 1 {
					update(name + ": " + tr.String())
				} else {
					update(tr.String())
				}
			}
		}
		rep, err := publish.Sync(ctx, r.Streamdir, m.Stream, target, prune, transferred)
		if err != nil {
			return "", err
		}
		tr := rep.Transfer
		slog.Info("Published", "video", r.Name, "target", target.String(),
			"uploaded", len(rep.Uploaded), "unchanged", len(rep.Skipped), "deleted", len(rep.Deleted),
			"bytes", tr.Copied, "elapsed", tr.Elapsed.Round(time.Millisecond))
		copied := ""
		if tr.Copied > 0 {
			copied = " (" + publish.Bytes(tr.Copied)
			if rate := tr.Rate(); rate > 0 {
				copied += " at " + publish.Bytes(int64(rate)) + "/s"
			}
			copied += ")"
		}
		summary = append(summary, fmt.Sprintf("%s: %d uploaded%s, %d unchanged", name, len(rep.Uploaded), copied, len(rep.Skipped)))
	}
	return strings.Join(summary, "; "), nil
}

func openTarget(t *config.PublishTarget) (publish.Target, error) {
	if t.Dir != "" {
		return publish.Dir{Root: t.Dir}, nil
	}
	if t.Link != "" {
		return publish.Dir{Root: t.Link, Link: true}, nil
	}
	return publish.NewS3(publish.S3Config{
		Endpoint: t.S3.Endpoint,
		Bucket:   t.S3.Bucket,
		Prefix:   t.S3.Prefix,
		Region:   t.S3.Region,
		Profile:  t.S3.Profile,
	})
}

// delivery is one run of a delivery command.
type delivery struct {
	target  string // the publish target it's for
	command string
	argv    []string
	dir     string // the streamdir it runs in
}

// newDelivery is the command of r's publish target named target, for
// r's stream or files, files.
func newDelivery(r *config.Resolved, target string, files []string) (delivery, error) {
	t := r.Publish.Targets[target].Command
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = filepath.Join(r.Streamdir, filepath.FromSlash(f))
	}
	argv, err := r.Commands[t.Name].Expand(t.Params, r.Name, r.Streamdir, paths)
	if err != nil {
		return delivery{}, fmt.Errorf("command %s: %w", t.Name, err)
	}
	return delivery{target: target, command: t.Name, argv: argv, dir: r.Streamdir}, nil
}

// run runs d, logging it as being for video.
func (d delivery) run(ctx context.Context, video string) error {
	cmd := exec.CommandContext(ctx, d.argv[0], d.argv[1:]...)
	cmd.Dir = d.dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	slog.Info("Running a delivery command", "video", video, "command", d.command, "argv", d.argv)
	start := time.Now()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("command %s: %w\n%s", d.command, err, tail(out.String(), 20))
	}
	slog.Info("Delivered", "video", video, "command", d.command, "elapsed", time.Since(start).Round(time.Second))
	return nil
}

// deliveries collects the commands to run once, after a run's videos.
type deliveries struct {
	mu   sync.Mutex
	list []delivery
}

// add adds d unless it's there already.
func (dl *deliveries) add(d delivery) {
	dl.mu.Lock()
	defer dl.mu.Unlock()
	same := func(o delivery) bool { return o.dir == d.dir && slices.Equal(o.argv, d.argv) }
	if !slices.ContainsFunc(dl.list, same) {
		dl.list = append(dl.list, d)
	}
}

// allVideos stands in for a video's name when reporting deliveries that
// are for every video of a run.
const allVideos = "(all videos)"

// run runs each command, even if others fail, so that one HyperDeck
// being off doesn't keep files from the next.
func (dl *deliveries) run(ctx context.Context) error {
	dl.mu.Lock()
	defer dl.mu.Unlock()
	if len(dl.list) == 0 {
		return nil
	}
	progress.StartVideo(ctx, allVideos)
	var errs []error
	for _, d := range dl.list {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		task := "publish " + d.target
		progress.StartTask(ctx, allVideos, task, d.command)
		err := d.run(ctx, allVideos)
		progress.FinishTask(ctx, allVideos, task, "ran "+d.command, err)
		if err != nil {
			errs = append(errs, fmt.Errorf("publish target %q: %w", d.target, err))
		}
	}
	err := errors.Join(errs...)
	progress.FinishVideo(ctx, allVideos, err)
	return err
}

// tail is the last n lines of s.
func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
