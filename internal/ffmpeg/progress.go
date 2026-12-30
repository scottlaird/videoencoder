package ffmpeg

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Progress is how far a running ffmpeg command has got.
type Progress struct {
	// Encoded is how much of the input the command has written, and
	// Total the input's duration.
	Encoded, Total time.Duration
	// Frames is how many frames of video the command has written, to its
	// first output if it has several; 0 if that's not known.
	Frames int64
	// Elapsed is the command's wall time so far.
	Elapsed time.Duration
	// Worker is the cluster worker running the command, "" if it runs
	// here. Waiting is true while it's queued for a worker.
	Worker  string
	Waiting bool
	// Stalled is how long a worker's command has gone without encoding
	// anything more, once the master thinks it's stuck.
	Stalled time.Duration
}

// Fraction is the share of the input encoded, from 0 to 1, or 0 if
// the input's duration is unknown.
func (p Progress) Fraction() float64 {
	if p.Total <= 0 {
		return 0
	}
	return min(max(float64(p.Encoded)/float64(p.Total), 0), 1)
}

// Remaining estimates the time left, assuming the rest goes as fast
// as the part so far. ok is false until there's enough to go on: some
// of the input encoded and a few seconds spent.
func (p Progress) Remaining() (d time.Duration, ok bool) {
	f := p.Fraction()
	if f <= 0.01 || p.Elapsed < 3*time.Second {
		return 0, false
	}
	return time.Duration(float64(p.Elapsed) * (1 - f) / f), true
}

// FPS is the frames encoded per second so far, averaged since the
// command began, or 0 until there's enough to go on.
func (p Progress) FPS() float64 {
	if p.Frames <= 0 || p.Elapsed < time.Second {
		return 0
	}
	return float64(p.Frames) / p.Elapsed.Seconds()
}

// String says how far the command has got, for people: "15% · 2:00
// at 68 fps, about 11:20 left", after "on render1 · " if a worker runs it, or
// "waiting for a worker" while it's queued for one. A stalled one's
// time left is replaced by "stalled, no progress for 20:00". A worker's command
// that hasn't reported yet is just "on render1".
func (p Progress) String() string {
	if p.Waiting {
		return "waiting for a worker"
	}
	if p.Worker != "" && p.Elapsed == 0 && p.Encoded == 0 && p.Stalled == 0 {
		return "on " + p.Worker
	}
	s := fmt.Sprintf("%d%% · %s", int(p.Fraction()*100), clock(p.Elapsed))
	if fps := p.FPS(); fps >= 10 {
		s += fmt.Sprintf(" at %.0f fps", fps)
	} else if fps > 0 {
		s += fmt.Sprintf(" at %.1f fps", fps)
	}
	if p.Stalled > 0 {
		s += ", stalled, no progress for " + clock(p.Stalled)
	} else if left, ok := p.Remaining(); ok {
		s += ", about " + clock(left) + " left"
	}
	if p.Worker != "" {
		s = "on " + p.Worker + " · " + s
	}
	return s
}

// clock writes d as m:ss, or h:mm:ss from an hour.
func clock(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// ProgressArgs are the options that make ffmpeg write its progress to
// fd 3 (the command's ExtraFiles[0]) once a second, for ReadProgress.
// They go right after the command name.
var ProgressArgs = []string{"-progress", "pipe:3", "-stats_period", "1"}

// ReadProgress reads ffmpeg's -progress output, blocks of key=value
// lines each ending with a "progress" key, and calls report with each
// block's out_time_us and frame count, and end true for the last
// ("progress=end"). It returns at EOF.
func ReadProgress(r io.Reader, report func(encoded time.Duration, frames int64, end bool)) {
	sc := bufio.NewScanner(r)
	var encoded time.Duration
	var frames int64
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		switch k {
		case "out_time_us":
			// "N/A" until the first frame is out.
			if us, err := strconv.ParseInt(v, 10, 64); err == nil {
				encoded = time.Duration(us) * time.Microsecond
			}
		case "frame":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				frames = n
			}
		case "progress":
			report(encoded, frames, v == "end")
		}
	}
}

// A ProgressRunner is a Runner that can also run an ffmpeg command
// reporting how far it has got through its input, which lasts total.
// progress is called every second or so while the command runs, and
// never after RunProgress returns.
type ProgressRunner interface {
	Runner
	RunProgress(ctx context.Context, argv []string, total time.Duration, progress func(Progress)) error
}

// RunProgress runs argv as Run does, with -progress writing to a pipe
// that it reads to report progress. Commands other than ffmpeg just
// run.
func (r ExecRunner) RunProgress(ctx context.Context, argv []string, total time.Duration, progress func(Progress)) error {
	if len(argv) == 0 || filepath.Base(argv[0]) != "ffmpeg" {
		return r.Run(ctx, argv)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	defer pr.Close()
	argv = slices.Insert(slices.Clone(argv), 1, ProgressArgs...)
	start := time.Now()
	started := false
	done := make(chan struct{})
	err = r.run(ctx, argv, pw, func() {
		started = true
		go func() {
			defer close(done)
			ReadProgress(pr, func(encoded time.Duration, frames int64, end bool) {
				// The last report's out_time stops a frame short of
				// the end; it's done.
				if end && total > 0 {
					encoded = total
				}
				progress(Progress{Encoded: encoded, Total: total, Frames: frames, Elapsed: time.Since(start)})
			})
		}()
	})
	if started {
		<-done
	}
	return err
}
