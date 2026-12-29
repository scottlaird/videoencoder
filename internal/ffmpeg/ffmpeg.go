// Package ffmpeg runs ffmpeg jobs, rebuilding only stale outputs.
//
// Several jobs that read the same input can share one ffmpeg process,
// so the input is decoded once for all of them.
package ffmpeg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/state"
)

// Runner runs an external command given as an argument vector.
type Runner interface {
	Run(ctx context.Context, argv []string) error
}

// ExecRunner runs commands as subprocesses.
type ExecRunner struct {
	Stdout, Stderr io.Writer
}

func (r ExecRunner) Run(ctx context.Context, argv []string) error {
	return r.run(ctx, argv, nil, nil)
}

// run runs argv. extra, if set, is the command's fd 3; run closes it
// once the command has started (or failed to), so a reader of its
// other end sees EOF when the command exits. started, if set, is
// called once the command is running, before run waits for it.
func (r ExecRunner) run(ctx context.Context, argv []string, extra *os.File, started func()) error {
	closeExtra := func() {
		if extra != nil {
			extra.Close()
			extra = nil
		}
	}
	defer closeExtra()
	if len(argv) == 0 {
		return errors.New("empty command")
	}
	argv = Quiet(argv)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	stopGently(cmd)
	cmd.Env = QuietEnv()
	if extra != nil {
		cmd.ExtraFiles = []*os.File{extra}
	}
	var out bytes.Buffer
	var stderr *dropNoise
	quiet := chatty[filepath.Base(argv[0])]
	if quiet {
		// Keep its report to itself unless something goes wrong.
		cmd.Stdout, cmd.Stderr = &out, &out
	} else {
		cmd.Stdout = r.Stdout
		if r.Stderr != nil {
			stderr = newDropNoise(r.Stderr)
			cmd.Stderr = stderr
		}
	}
	err := cmd.Start()
	// The child has its own copy of extra now.
	closeExtra()
	if err == nil {
		if started != nil {
			started()
		}
		err = cmd.Wait()
		reportProcess(ctx, cmd.ProcessState)
	}
	if stderr != nil {
		stderr.Flush()
	}
	if err != nil {
		if quiet && r.Stderr != nil {
			r.Stderr.Write(out.Bytes())
		}
		return fmt.Errorf("running %s: %w", argv[0], err)
	}
	return nil
}

// chatty are tools that describe everything they do, with no option to
// stop: avifgainmaputil prints each image's properties. ExecRunner
// shows their output only when they fail.
var chatty = map[string]bool{"avifgainmaputil": true}

// Job produces one output from one input.
type Job struct {
	Input  string
	Output string
	// Base is the shared part of the command, including the input:
	// "ffmpeg ... -i input". Jobs batched together must have equal Base.
	Base []string
	// InputArgs are the options in Base that go before the input and
	// apply to this kind of job alone, such as decoding on a GPU. They're
	// here for callers that run the job's Args on another input.
	InputArgs []string
	// Args are the output options that precede Output on the command line.
	Args []string

	// Slot names what the output is for, such as "main/av1-2160"; Key
	// identifies how it is built and is part of Output's name. Source
	// identifies the input's content.
	Slot, Key, Source string

	// Reason is why a batch builds the job, such as "settings changed",
	// or state.UpToDate if it doesn't; set when it's added to one.
	Reason string

	// Pin, if set, is the class of device the job's hardware encoder
	// must use, such as "qsv/A310": the one its quality was tuned on,
	// since another may encode differently. A cluster runs the job only
	// on that class; here it's ignored.
	Pin string

	// Tag makes the partial file's name unique to one attempt, so that
	// two hosts building the same output on shared storage never write
	// the same file. "" means DefaultTag(): this host and process.
	Tag string
}

// DefaultTag is "<host>-<pid>", naming this process's attempts.
func DefaultTag() string {
	return hostTag() + "-" + strconv.Itoa(os.Getpid())
}

// hostTag is this host's short name, made safe for a file name.
func hostTag() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		h = "unknown"
	}
	h, _, _ = strings.Cut(h, ".")
	return strings.Map(func(r rune) rune {
		if r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, h)
}

func (j *Job) tag() string {
	if j.Tag != "" {
		return j.Tag
	}
	return DefaultTag()
}

// Cmdline is the job's command, naming the final output rather than
// the partial file ffmpeg actually writes.
func (j *Job) Cmdline() string {
	return strings.Join(j.Base, " ") + " " + strings.Join(append(slices.Clone(j.Args), j.Output), " ")
}

// isPattern reports whether Output is an image2 sequence pattern such as
// "thumbs.KEY/%d.jpg". Its directory is the unit of output.
func (j *Job) isPattern() bool { return strings.Contains(filepath.Base(j.Output), "%") }

// Result is the file or directory that appears when the job finishes.
func (j *Job) Result() string {
	if j.isPattern() {
		return filepath.Dir(j.Output)
	}
	return j.Output
}

// partial is where result is written until it is complete:
// "<result>.partial-<tag>", with a file's extension kept last so ffmpeg
// can still infer the container.
func (j *Job) partial() string {
	return j.partialFor(j.tag())
}

func (j *Job) partialFor(tag string) string {
	r := j.Result()
	if j.isPattern() {
		return r + ".partial-" + tag
	}
	ext := filepath.Ext(r)
	return strings.TrimSuffix(r, ext) + ".partial-" + tag + ext
}

// removeOwnStalePartials deletes partials of j left by earlier attempts
// on this host, such as a run that was killed. Other hosts' partials
// may still be in use, so they're left to whoever owns them. The
// caller holds the video's lock, so no other attempt here is running.
func (j *Job) removeOwnStalePartials() {
	allDigits := func(s string) bool {
		return s != "" && strings.Trim(s, "0123456789") == ""
	}
	own := j.partial()
	prefix, suffix := j.partialFor(hostTag()+"-"), ""
	if !j.isPattern() {
		ext := filepath.Ext(j.Result())
		prefix = strings.TrimSuffix(prefix, ext)
		suffix = ext
	}
	dir := filepath.Dir(prefix)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	base := filepath.Base(prefix)
	for _, e := range entries {
		name := e.Name()
		p := filepath.Join(dir, name)
		// Only "<host>-<pid>" tags: "fs2-" mustn't match host "fs2-new".
		pid, ok := strings.CutPrefix(name, base)
		if pid, ok = strings.CutSuffix(pid, suffix); !ok || p == own || !allDigits(pid) {
			continue
		}
		slog.Debug("Removing a stale partial output", "path", p)
		os.RemoveAll(p)
	}
}

// writePath is the output argument ffmpeg is given.
func (j *Job) writePath() string {
	if j.isPattern() {
		return filepath.Join(j.partial(), filepath.Base(j.Output))
	}
	return j.partial()
}

// Batch is a set of jobs run as a single ffmpeg process, recording
// what it builds in Manifest.
type Batch struct {
	Manifest *state.Manifest
	Jobs     []*Job
	// Progress, if set, is called every second or so while the batch
	// runs, with how far ffmpeg has got through its input, which lasts
	// Duration (0 if unknown), when the Runner is a ProgressRunner.
	Progress func(Progress)
	Duration time.Duration
}

// AddIfNeeded adds j unless its output already exists, and reports
// whether it did. j.Reason says why it's built, or that it's up to
// date. Each decision is logged at debug level; progress reports
// carry it for people.
func (b *Batch) AddIfNeeded(j *Job) (bool, error) {
	_, err := os.Stat(j.Result())
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	j.Reason = b.Manifest.Explain(j.Slot, j.Key, j.Source, exists)
	if j.Reason == state.UpToDate {
		slog.Debug("Up to date", "slot", j.Slot, "output", filepath.Base(j.Result()))
		return false, nil
	}
	slog.Debug("Building", "slot", j.Slot, "output", filepath.Base(j.Result()), "reason", j.Reason)
	b.Jobs = append(b.Jobs, j)
	return true, nil
}

// Add adds j whether or not its output exists, replacing it.
func (b *Batch) Add(j *Job) {
	j.Reason = "forced"
	slog.Debug("Building", "slot", j.Slot, "output", filepath.Base(j.Result()), "reason", j.Reason)
	os.RemoveAll(j.Result())
	b.Jobs = append(b.Jobs, j)
}

// Argv is the combined command line for every job in the batch.
//
// The global options in deviceOptions may appear in a job's Args, since
// an encoder's arguments are where a config names its device, but
// ffmpeg takes each only once: they're moved to just after the program
// name, once for each distinct value.
func (b *Batch) Argv() ([]string, error) {
	if len(b.Jobs) == 0 {
		return nil, nil
	}
	first := b.Jobs[0]
	var global, outputs []string
	for _, j := range b.Jobs {
		if !slices.Equal(first.Base, j.Base) {
			return nil, fmt.Errorf("can't batch %q with %q: base commands differ", j.Output, first.Output)
		}
		for i := 0; i < len(j.Args); i++ {
			if a := j.Args[i]; deviceOptions[a] && i+1 < len(j.Args) {
				if !hasPair(global, a, j.Args[i+1]) {
					global = append(global, a, j.Args[i+1])
				}
				i++
				continue
			}
			outputs = append(outputs, j.Args[i])
		}
		outputs = append(outputs, j.writePath())
	}
	argv := slices.Concat(first.Base[:1], global, first.Base[1:], outputs)
	return argv, nil
}

// deviceOptions are ffmpeg's global options that set up hardware
// devices, each taking a value.
var deviceOptions = map[string]bool{
	"-init_hw_device":   true,
	"-filter_hw_device": true,
	"-qsv_device":       true,
	"-vaapi_device":     true,
}

// hasPair reports whether args holds opt followed by val.
func hasPair(args []string, opt, val string) bool {
	for i := 0; i+1 < len(args); i += 2 {
		if args[i] == opt && args[i+1] == val {
			return true
		}
	}
	return false
}

// ByBase divides b into batches whose jobs can share an ffmpeg process,
// since they have equal Base commands, in the order of each one's first
// job. If they all can, that's b itself.
func (b *Batch) ByBase() []*Batch {
	var out []*Batch
	for _, j := range b.Jobs {
		i := slices.IndexFunc(out, func(o *Batch) bool { return slices.Equal(o.Jobs[0].Base, j.Base) })
		if i < 0 {
			i = len(out)
			out = append(out, &Batch{Manifest: b.Manifest, Progress: b.Progress, Duration: b.Duration})
		}
		out[i].Jobs = append(out[i].Jobs, j)
	}
	if len(out) == 1 {
		return []*Batch{b}
	}
	return out
}

// Run builds every job in the batch. Outputs appear under their final
// names, and in the manifest, only if ffmpeg succeeds; on failure no
// partial output is left behind. Each output replaces, and deletes, the
// one previously built for its slot.
func (b *Batch) Run(ctx context.Context, r Runner) error {
	argv, err := b.Argv()
	if err != nil || argv == nil {
		return err
	}
	for _, j := range b.Jobs {
		j.removeOwnStalePartials()
		dir := filepath.Dir(j.writePath())
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("creating output directory: %w", err)
		}
	}

	slog.Info("Running ffmpeg", "outputs", len(b.Jobs), "argv", argv)
	if pin := b.pin(); pin != "" {
		ctx = WithPin(ctx, pin)
	}
	if pr, ok := r.(ProgressRunner); ok && b.Progress != nil {
		err = pr.RunProgress(ctx, argv, b.Duration, b.Progress)
	} else {
		err = r.Run(ctx, argv)
	}
	if err != nil {
		b.removePartials()
		return err
	}

	var errs []error
	for _, j := range b.Jobs {
		if err := os.Rename(j.partial(), j.Result()); err != nil {
			errs = append(errs, fmt.Errorf("finishing %q: %w", j.Result(), err))
			continue
		}
		errs = append(errs, b.Manifest.Record(j.Slot, state.Entry{
			Key:    j.Key,
			Output: filepath.Base(j.Result()),
			Source: j.Source,
			Args:   j.Cmdline(),
		}))
	}
	errs = append(errs, b.Manifest.Save())
	return errors.Join(errs...)
}

// pin is the pin of the batch's jobs. Jobs pinned to different
// classes can't share a device; the first's wins, with a warning.
func (b *Batch) pin() string {
	pin := ""
	for _, j := range b.Jobs {
		switch {
		case j.Pin == "" || j.Pin == pin:
		case pin == "":
			pin = j.Pin
		default:
			slog.Warn("A batch's renditions were tuned on different devices; running them all on the first's", "pin", pin, "other", j.Pin, "output", filepath.Base(j.Output))
		}
	}
	return pin
}

type pinKey struct{}

// WithPin returns ctx carrying pin for the commands run with it: the
// class of device their hardware encoder must use. See Job.Pin.
func WithPin(ctx context.Context, pin string) context.Context {
	return context.WithValue(ctx, pinKey{}, pin)
}

// PinOf is the pin ctx carries, or "".
func PinOf(ctx context.Context) string {
	p, _ := ctx.Value(pinKey{}).(string)
	return p
}

func (b *Batch) removePartials() {
	for _, j := range b.Jobs {
		os.RemoveAll(j.partial())
	}
}

// RunIfNeeded builds j on its own if it is stale, or if force is set.
func RunIfNeeded(ctx context.Context, r Runner, m *state.Manifest, j *Job, force bool) error {
	b := Batch{Manifest: m}
	if force {
		b.Add(j)
	} else if _, err := b.AddIfNeeded(j); err != nil {
		return err
	}
	return b.Run(ctx, r)
}
