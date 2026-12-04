package ffmpeg

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/scottlaird/videoencoder/internal/state"
)

// fakeRunner records commands and "encodes" by creating every output
// argument, i.e. each argument containing ".partial".
type fakeRunner struct {
	calls [][]string
	err   error
}

func (f *fakeRunner) Run(_ context.Context, argv []string) error {
	f.calls = append(f.calls, argv)
	for _, a := range argv {
		if !strings.Contains(a, ".partial") {
			continue
		}
		if strings.Contains(a, "%") {
			a = strings.Replace(a, "%d", "1", 1)
		}
		if err := os.WriteFile(a, []byte("encoded"), 0o644); err != nil {
			return err
		}
	}
	return f.err
}

func newJob(dir, slot, key string, args ...string) *Job {
	in := filepath.Join(dir, "in.mov")
	return &Job{
		Input:  in,
		Output: filepath.Join(dir, "out", slot+"."+key+".mp4"),
		Base:   []string{"ffmpeg", "-y", "-i", in},
		Args:   args,
		Slot:   slot,
		Key:    key,
		Source: "src1",
		Tag:    "h-1",
	}
}

func manifest(t *testing.T, dir string) *state.Manifest {
	t.Helper()
	m, err := state.Load(filepath.Join(dir, "out"), "v")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestCmdline(t *testing.T) {
	j := &Job{Output: "out.mp4", Base: []string{"ffmpeg", "-i", "in.mov"}, Args: []string{"-crf", "20"}}
	if got, want := j.Cmdline(), "ffmpeg -i in.mov -crf 20 out.mp4"; got != want {
		t.Errorf("Cmdline() = %q, want %q", got, want)
	}
	if len(j.Args) != 2 {
		t.Errorf("Cmdline() modified Args: %v", j.Args)
	}
}

func TestPaths(t *testing.T) {
	tests := []struct{ output, result, partial, write string }{
		{"d/video.k.mp4", "d/video.k.mp4", "d/video.k.partial-h-1.mp4", "d/video.k.partial-h-1.mp4"},
		{"d/thumbs.k/%d.jpg", "d/thumbs.k", "d/thumbs.k.partial-h-1", "d/thumbs.k.partial-h-1/%d.jpg"},
	}
	for _, tt := range tests {
		j := &Job{Output: tt.output, Tag: "h-1"}
		if j.Result() != tt.result || j.partial() != tt.partial || j.writePath() != tt.write {
			t.Errorf("%s: result %q partial %q write %q", tt.output, j.Result(), j.partial(), j.writePath())
		}
	}
}

func TestBatchRun(t *testing.T) {
	dir := t.TempDir()
	a := newJob(dir, "a", "k1", "-c:v", "libx264")
	b := newJob(dir, "b", "k1", "-c:v", "libx265")

	batch := Batch{Manifest: manifest(t, dir)}
	for _, j := range []*Job{a, b} {
		added, err := batch.AddIfNeeded(j)
		if err != nil || !added {
			t.Fatalf("AddIfNeeded(%s) = %v, %v; want true, nil", j.Slot, added, err)
		}
	}
	r := &fakeRunner{}
	if err := batch.Run(context.Background(), r); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	want := []string{
		"ffmpeg", "-y", "-i", filepath.Join(dir, "in.mov"),
		"-c:v", "libx264", filepath.Join(dir, "out", "a.k1.partial-h-1.mp4"),
		"-c:v", "libx265", filepath.Join(dir, "out", "b.k1.partial-h-1.mp4"),
	}
	if len(r.calls) != 1 || !slices.Equal(r.calls[0], want) {
		t.Errorf("ran %q, want one call %q", r.calls, want)
	}
	for _, j := range []*Job{a, b} {
		if !exists(j.Output) || exists(j.partial()) {
			t.Errorf("%s: output in place %v, partial left %v", j.Slot, exists(j.Output), exists(j.partial()))
		}
	}

	// A fresh run, with the manifest reloaded from disk, has nothing to do.
	again := Batch{Manifest: manifest(t, dir)}
	for _, j := range []*Job{a, b} {
		if added, err := again.AddIfNeeded(j); err != nil || added {
			t.Errorf("second AddIfNeeded(%s) = %v, %v; want false, nil", j.Slot, added, err)
		}
	}

	// New settings for b build b under a new name and delete the old one.
	b2 := newJob(dir, "b", "k2", "-c:v", "libx265", "-crf", "18")
	changed := Batch{Manifest: manifest(t, dir)}
	for _, j := range []*Job{a, b2} {
		if _, err := changed.AddIfNeeded(j); err != nil {
			t.Fatal(err)
		}
	}
	if len(changed.Jobs) != 1 || changed.Jobs[0] != b2 {
		t.Fatalf("after changing b: batch has %d jobs, want only b", len(changed.Jobs))
	}
	if reason := changed.Manifest.Explain("b", "k2", "src1", false); reason != state.SettingsChange {
		t.Errorf("Explain() = %q, want %q", reason, state.SettingsChange)
	}
	if err := changed.Run(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if exists(b.Output) || !exists(b2.Output) {
		t.Errorf("old output kept %v, new output present %v", exists(b.Output), exists(b2.Output))
	}
}

func TestBatchRunPattern(t *testing.T) {
	dir := t.TempDir()
	j := &Job{
		Input:  filepath.Join(dir, "in.mov"),
		Output: filepath.Join(dir, "out", "thumbs.k1", "%d.jpg"),
		Base:   []string{"ffmpeg", "-i", "in.mov"},
		Slot:   "thumbs", Key: "k1",
	}
	b := Batch{Manifest: manifest(t, dir)}
	if err := RunIfNeeded(context.Background(), &fakeRunner{}, b.Manifest, j, false); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dir, "out", "thumbs.k1", "1.jpg")) || exists(j.partial()) {
		t.Error("pattern output wasn't moved into place as a directory")
	}
}

func TestBatchRunFailure(t *testing.T) {
	dir := t.TempDir()
	j := newJob(dir, "a", "k1")
	b := Batch{Manifest: manifest(t, dir)}
	if _, err := b.AddIfNeeded(j); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("ffmpeg exploded")
	if err := b.Run(context.Background(), &fakeRunner{err: boom}); !errors.Is(err, boom) {
		t.Fatalf("Run() = %v, want %v", err, boom)
	}
	if exists(j.Output) || exists(j.partial()) {
		t.Error("output or partial exists after a failed run")
	}
	if got := manifest(t, dir).Explain("a", "k1", "src1", false); got != state.New {
		t.Errorf("after failure Explain() = %q, want %q", got, state.New)
	}
}

func TestBatchMismatchedBase(t *testing.T) {
	dir := t.TempDir()
	a := newJob(dir, "a", "k")
	b := newJob(dir, "b", "k")
	b.Base = []string{"ffmpeg", "-i", "other.mov"}
	batch := Batch{Jobs: []*Job{a, b}}
	if _, err := batch.Argv(); err == nil {
		t.Error("Argv() with different bases: got nil error, want one")
	}
}

// Device options in jobs' arguments are global, so a batch gives each
// once, ahead of the input.
func TestBatchDeviceOptions(t *testing.T) {
	dir := t.TempDir()
	a := newJob(dir, "a", "k")
	b := newJob(dir, "b", "k")
	a.Base = []string{"ffmpeg", "-y", "-i", "in.mov"}
	b.Base = a.Base
	a.Args = []string{"-c:v", "hevc_qsv", "-qsv_device", "/dev/dri/renderD129", "-global_quality", "30"}
	b.Args = []string{"-c:v", "hevc_qsv", "-qsv_device", "/dev/dri/renderD129", "-global_quality", "31"}
	batch := Batch{Jobs: []*Job{a, b}}
	got, err := batch.Argv()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ffmpeg", "-qsv_device", "/dev/dri/renderD129", "-y", "-i", "in.mov",
		"-c:v", "hevc_qsv", "-global_quality", "30", a.writePath(),
		"-c:v", "hevc_qsv", "-global_quality", "31", b.writePath()}
	if !slices.Equal(got, want) {
		t.Errorf("Argv() =\n%q\nwant\n%q", got, want)
	}
}

func TestQuiet(t *testing.T) {
	tests := []struct {
		name       string
		argv, want []string
	}{
		{
			name: "x265 output gets log-level",
			argv: []string{"ffmpeg", "-i", "in", "-c:v", "libx265", "-crf", "20", "out.mp4"},
			want: []string{"ffmpeg", "-i", "in", "-c:v", "libx265", "-x265-params", "log-level=error", "-crf", "20", "out.mp4"},
		},
		{
			name: "merged into the output's own x265-params",
			argv: []string{"ffmpeg", "-i", "in", "-c:v", "libx265", "-x265-params", "aq-mode=3", "out.mp4"},
			want: []string{"ffmpeg", "-i", "in", "-c:v", "libx265", "-x265-params", "aq-mode=3:log-level=error", "out.mp4"},
		},
		{
			name: "a log-level already given is kept",
			argv: []string{"ffmpeg", "-c:v", "libx265", "-x265-params", "log-level=info", "out.mp4"},
			want: []string{"ffmpeg", "-c:v", "libx265", "-x265-params", "log-level=info", "out.mp4"},
		},
		{
			name: "each x265 output in a batch, and nothing else",
			argv: []string{"ffmpeg", "-i", "in", "-c:v", "libx265", "a.mp4", "-c:v", "libsvtav1", "b.mp4", "-c:v", "libx265", "-x265-params", "x=1", "c.mp4"},
			want: []string{"ffmpeg", "-i", "in", "-c:v", "libx265", "-x265-params", "log-level=error", "a.mp4", "-c:v", "libsvtav1", "b.mp4", "-c:v", "libx265", "-x265-params", "x=1:log-level=error", "c.mp4"},
		},
		{
			name: "other commands unchanged",
			argv: []string{"ffprobe", "-i", "in"},
			want: []string{"ffprobe", "-i", "in"},
		},
	}
	for _, tt := range tests {
		in := slices.Clone(tt.argv)
		if got := Quiet(tt.argv); !slices.Equal(got, tt.want) {
			t.Errorf("%s: Quiet() = %v, want %v", tt.name, got, tt.want)
		}
		if !slices.Equal(tt.argv, in) {
			t.Errorf("%s: Quiet modified its argument", tt.name)
		}
	}
}

func TestQuietEnv(t *testing.T) {
	for _, tt := range []struct{ name, quiet, user string }{
		{"SVT_LOG", "1", "3"},
		{"LIBVA_MESSAGING_LEVEL", "1", "2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.name, "")
			os.Unsetenv(tt.name)
			if want := tt.name + "=" + tt.quiet; !slices.Contains(QuietEnv(), want) {
				t.Errorf("QuietEnv() lacks %s", want)
			}
			t.Setenv(tt.name, tt.user)
			env := QuietEnv()
			if slices.Contains(env, tt.name+"="+tt.quiet) || !slices.Contains(env, tt.name+"="+tt.user) {
				t.Errorf("QuietEnv() overrode a %s already set", tt.name)
			}
		})
	}
}

func TestDefaultTag(t *testing.T) {
	j := &Job{Output: "d/video.k.mp4"}
	tag := DefaultTag()
	if got, want := j.partial(), "d/video.k.partial-"+tag+".mp4"; got != want {
		t.Errorf("partial() = %q, want %q", got, want)
	}
	if strings.ContainsAny(tag, "/. ") {
		t.Errorf("DefaultTag() = %q, want no path separators, dots or spaces", tag)
	}
}

func TestStalePartials(t *testing.T) {
	dir := t.TempDir()
	j := newJob(dir, "a", "k1")
	j.Tag = hostTag() + "-2"
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	// One left by a killed run here, one by another host's run that
	// may still be going, and an unrelated file.
	mine := filepath.Join(out, "a.k1.partial-"+hostTag()+"-1.mp4")
	theirs := filepath.Join(out, "a.k1.partial-elsewhere-1.mp4")
	other := filepath.Join(out, "b.k1.partial-"+hostTag()+"-1.mp4")
	longer := filepath.Join(out, "a.k1.partial-"+hostTag()+"-new-1.mp4") // host "<us>-new"
	for _, p := range []string{mine, theirs, other, longer} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b := Batch{Manifest: manifest(t, dir)}
	if _, err := b.AddIfNeeded(j); err != nil {
		t.Fatal(err)
	}
	if err := b.Run(context.Background(), &fakeRunner{}); err != nil {
		t.Fatal(err)
	}
	if got, want := [4]bool{exists(mine), exists(theirs), exists(other), exists(longer)}, [4]bool{false, true, true, true}; got != want {
		t.Errorf("after Run: mine, theirs, other, longer exist = %v, want %v", got, want)
	}
	if !exists(j.Output) {
		t.Error("output missing")
	}
}

// pinRunner records the pin each command ran with.
type pinRunner struct {
	fakeRunner
	pins []string
}

func (p *pinRunner) Run(ctx context.Context, argv []string) error {
	p.pins = append(p.pins, PinOf(ctx))
	return p.fakeRunner.Run(ctx, argv)
}

// A batch runs with its jobs' pin.
func TestBatchPin(t *testing.T) {
	dir := t.TempDir()
	a := newJob(dir, "a", "k1", "-c:v", "libx264")
	b := newJob(dir, "b", "k1", "-c:v", "hevc_qsv")
	b.Pin = "qsv/A310"
	batch := Batch{Manifest: manifest(t, dir), Jobs: []*Job{a, b}}
	r := &pinRunner{}
	if err := batch.Run(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.pins, []string{"qsv/A310"}) {
		t.Errorf("ran with pins %q, want qsv/A310", r.pins)
	}
}
