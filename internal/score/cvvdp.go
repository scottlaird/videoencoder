package score

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Executor runs a command, returning its standard output.
type Executor interface {
	Run(ctx context.Context, argv []string) ([]byte, error)
}

// Command is the Executor that runs real commands.
type Command struct{}

func (Command) Run(ctx context.Context, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
			msg = msg[i+1:]
		}
		return out, fmt.Errorf("%s: %w: %s", filepath.Base(argv[0]), err, msg)
	}
	// cvvdp can log an error, give up on a test and still exit 0.
	for line := range strings.Lines(stderr.String()) {
		if msg, ok := strings.CutPrefix(strings.TrimSpace(line), "[ERROR] "); ok {
			return out, fmt.Errorf("%s: %s", filepath.Base(argv[0]), msg)
		}
	}
	return out, nil
}

// CVVDP runs ColorVideoVDP's command-line tool.
type CVVDP struct {
	Bin  string // the cvvdp command; "cvvdp" if empty
	Exec Executor
	// Version is cvvdp's version, part of every scorer's identity.
	Version string
}

func (c *CVVDP) bin() string {
	if c.Bin == "" {
		return "cvvdp"
	}
	return c.Bin
}

// CVVDPVersion asks the Python that runs bin (found on PATH) which
// version of the cvvdp package it has.
func CVVDPVersion(ctx context.Context, ex Executor, bin string) (string, error) {
	path, err := exec.LookPath(bin)
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	line, _ := bufio.NewReader(f).ReadString('\n')
	f.Close()
	interp, ok := strings.CutPrefix(strings.TrimSpace(line), "#!")
	if !ok {
		return "", fmt.Errorf("%s isn't a Python script; set its version with -cvvdp-version", path)
	}
	argv := append(strings.Fields(interp), "-c", "import importlib.metadata as m; print(m.version('cvvdp'))")
	out, err := ex.Run(ctx, argv)
	if err != nil {
		return "", fmt.Errorf("cvvdp's version: %w", err)
	}
	v := strings.TrimSpace(string(out))
	if v == "" || strings.ContainsAny(v, " ,\n") {
		return "", fmt.Errorf("cvvdp's version: got %q", v)
	}
	return v, nil
}

// ScorerName is the identity of scoring with s: the metric, its
// version, the display model, and a hash of the display models file if
// one is given.
func (c *CVVDP) ScorerName(s *ScorerConfig) (string, error) {
	name := fmt.Sprintf("cvvdp %s %s", c.Version, s.Display)
	if s.DisplayModels != "" {
		data, err := os.ReadFile(s.DisplayModels)
		if err != nil {
			return "", err
		}
		h := sha256.Sum256(data)
		name += " models=" + hex.EncodeToString(h[:])[:12]
	}
	return name, nil
}

// Score scores each of tests against ref, in one run of cvvdp, and
// returns their JODs in order. tmp is a directory for its result file.
func (c *CVVDP) Score(ctx context.Context, s *ScorerConfig, ref string, tests []string, tmp string) ([]float64, error) {
	res, err := os.CreateTemp(tmp, "cvvdp-*.csv")
	if err != nil {
		return nil, err
	}
	res.Close()
	defer os.Remove(res.Name())
	argv := []string{c.bin(), "--quiet", "--result", res.Name(), "--display", s.Display}
	if s.DisplayModels != "" {
		argv = append(argv, "--config-paths", s.DisplayModels)
	}
	if s.Device != "" {
		argv = append(argv, "--device", s.Device)
	}
	if s.GPUMem > 0 {
		argv = append(argv, "--gpu-mem", strconv.FormatFloat(s.GPUMem, 'f', -1, 64))
	}
	argv = append(argv, "--ref", ref, "--test")
	argv = append(argv, tests...)
	// Each retry fixes one complaint: --ffmpeg-cc once, and a higher
	// --temp-resample at most once per test.
	resample := 0.0
	for range 2 + len(tests) {
		_, err = c.Exec.Run(ctx, argv)
		if err == nil {
			break
		}
		if strings.Contains(err.Error(), "--ffmpeg-cc") && !slices.Contains(argv, "--ffmpeg-cc") {
			// Its GPU color conversion can't do some pixel formats, such
			// as full-range yuvj420p, and it asks for ffmpeg's instead,
			// which is slower.
			slog.Info("Retrying with --ffmpeg-cc", "ref", ref, "err", err)
			argv = slices.Insert(argv, 1, "--ffmpeg-cc")
			continue
		}
		if fps, ok := nearRates(err.Error()); ok && fps > resample {
			// Containers with millisecond timestamps, such as Matroska
			// and Ogg, give 60000/1001 fps video a rate a few parts in
			// 10^8 off, which cvvdp refuses to compare. Resampling both
			// to the higher of the two rates maps every frame to itself
			// (the frame index is floor((n+0.5)*rate/resample)), so
			// the score is the one exactly matching rates would get.
			slog.Info("Retrying with --temp-resample", "ref", ref, "fps", fps, "err", err)
			v := strconv.FormatFloat(fps, 'g', -1, 64)
			if i := slices.Index(argv, "--temp-resample"); i >= 0 {
				argv[i+1] = v
			} else {
				argv = slices.Insert(argv, 1, "--temp-resample", v)
			}
			resample = fps
			continue
		}
		break
	}
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(res.Name())
	if err != nil {
		return nil, err
	}
	return parseCVVDPResult(data, tests)
}

// cvvdp's complaints that a test's frame rate differs from the
// reference's, without and with --temp-resample.
var (
	rateMismatch = regexp.MustCompile(`test is ([0-9.e+-]+) fps, reference is ([0-9.e+-]+) fps`)
	resampleMax  = regexp.MustCompile(`fps of the test \(([0-9.e+-]+)\) or reference video \(([0-9.e+-]+)\)`)
)

// nearRates reports whether msg is cvvdp refusing a test whose frame
// rate is within 0.01% of the reference's, and if so the higher of the
// two. Rates further apart are real differences, which resampling
// would hide.
func nearRates(msg string) (float64, bool) {
	m := rateMismatch.FindStringSubmatch(msg)
	if m == nil {
		m = resampleMax.FindStringSubmatch(msg)
	}
	if m == nil {
		return 0, false
	}
	test, err1 := strconv.ParseFloat(m[1], 64)
	ref, err2 := strconv.ParseFloat(m[2], 64)
	if err1 != nil || err2 != nil || test <= 0 || ref <= 0 || math.Abs(test-ref) > 1e-4*ref {
		return 0, false
	}
	return max(test, ref), true
}

// parseCVVDPResult reads cvvdp's --result file: a header, then
// "test, reference, value" for each test, in order.
func parseCVVDPResult(data []byte, tests []string) ([]float64, error) {
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != len(tests)+1 {
		return nil, fmt.Errorf("cvvdp gave %d results for %d encodes", len(lines)-1, len(tests))
	}
	out := make([]float64, len(tests))
	for i, l := range lines[1:] {
		if !strings.HasPrefix(l, tests[i]+", ") {
			return nil, fmt.Errorf("cvvdp result %d is for %q, want %s", i, l, tests[i])
		}
		f := l[strings.LastIndex(l, ", ")+2:]
		v, err := strconv.ParseFloat(strings.TrimSpace(f), 64)
		if err != nil {
			return nil, fmt.Errorf("cvvdp result for %s: %w", tests[i], err)
		}
		out[i] = v
	}
	return out, nil
}
