package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/publish"
	"github.com/scottlaird/videoencoder/internal/state"
)

// publishVideo copies r's stream, as recorded by its last render, to
// each publish.to target, and summarizes what it copied. update, if it
// isn't nil, hears how far the copying has got, about once a second:
// "1.2 GB of 4.8 GB · 112 MB/s · 3 of 20 files", after the target's
// name when there's more than one.
func publishVideo(ctx context.Context, r *config.Resolved, prune bool, update func(string)) (string, error) {
	if len(r.Publish.To) == 0 {
		return "", nil
	}
	m, err := state.Load(r.Outdir, r.Name)
	if err != nil {
		return "", err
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
			detail, err := runDelivery(ctx, r, t.Command, m.Stream)
			if err != nil {
				return "", fmt.Errorf("publish target %q: %w", name, err)
			}
			summary = append(summary, name+": "+detail)
			continue
		}
		if prune && !t.PerVideo {
			return "", fmt.Errorf("publish target %q: --prune needs {name} in its dir or prefix, so it can't delete other videos", name)
		}
		target, err := openTarget(t)
		if err != nil {
			return "", fmt.Errorf("publish target %q: %w", name, err)
		}
		var progress func(publish.Transfer)
		if update != nil {
			progress = func(tr publish.Transfer) {
				if len(r.Publish.To) > 1 {
					update(name + ": " + tr.String())
				} else {
					update(tr.String())
				}
			}
		}
		rep, err := publish.Sync(ctx, r.Streamdir, m.Stream, target, prune, progress)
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

// runDelivery runs the delivery command t names for r, whose stream or
// files are files, in r's streamdir, and says what it ran.
func runDelivery(ctx context.Context, r *config.Resolved, t *config.CommandTarget, files []string) (string, error) {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = filepath.Join(r.Streamdir, filepath.FromSlash(f))
	}
	argv, err := r.Commands[t.Name].Expand(t.Params, r.Name, r.Streamdir, paths)
	if err != nil {
		return "", fmt.Errorf("command %s: %w", t.Name, err)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = r.Streamdir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	slog.Info("Running a delivery command", "video", r.Name, "command", t.Name, "argv", argv)
	start := time.Now()
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("command %s: %w\n%s", t.Name, err, tail(out.String(), 20))
	}
	slog.Info("Delivered", "video", r.Name, "command", t.Name, "elapsed", time.Since(start).Round(time.Second))
	return "ran " + t.Name, nil
}

// tail is the last n lines of s.
func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
