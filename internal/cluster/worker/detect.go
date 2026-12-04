package worker

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

// RunFunc runs argv and returns its combined output.
type RunFunc func(ctx context.Context, argv []string) ([]byte, error)

func execOutput(ctx context.Context, argv []string) ([]byte, error) {
	return exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput()
}

// defaultSessions is how many encodes at once a device of each kind
// takes when worker.yaml doesn't say.
var defaultSessions = map[string]int{"qsv": 2, "nvenc": 3, "vaapi": 2, "videotoolbox": 2, "amf": 2}

// Detect finds the encoders the ffmpeg at bin has, and the devices
// behind its hardware encoders. Software encoders are taken as ffmpeg
// lists them. Each hardware encoder must also pass a test encode of a
// few frames, since ffmpeg lists encoders it was built with whether or
// not the host has a device for them. devices are the ones worker.yaml
// lists; a kind of hardware encoder that works but isn't listed gets
// its default device. run runs commands; nil runs them as subprocesses.
func Detect(ctx context.Context, bin string, devices []api.Device, run RunFunc) ([]string, []api.Device, error) {
	if run == nil {
		run = execOutput
	}
	out, err := run(ctx, []string{bin, "-hide_banner", "-encoders"})
	if err != nil {
		return nil, nil, err
	}
	listed := parseEncoders(out)
	var encoders []string
	works := map[string]bool{} // device kinds with a working encoder
	for _, e := range listed {
		kind := api.DeviceKind(e)
		if kind == "" {
			encoders = append(encoders, e)
			continue
		}
		if testEncode(ctx, bin, e, run) {
			encoders = append(encoders, e)
			works[kind] = true
		} else {
			slog.Debug("Hardware encoder listed but not working", "encoder", e)
		}
	}
	var devs []api.Device
	for _, d := range devices {
		if !works[d.Kind] {
			slog.Warn("worker.yaml lists a device whose encoders don't work here", "kind", d.Kind, "path", d.Path)
			continue
		}
		if d.Sessions <= 0 {
			d.Sessions = defaultSessions[d.Kind]
		}
		devs = append(devs, d)
	}
	for kind := range works {
		if !slices.ContainsFunc(devs, func(d api.Device) bool { return d.Kind == kind }) {
			devs = append(devs, api.Device{Kind: kind, Sessions: defaultSessions[kind]})
		}
	}
	slices.SortFunc(devs, func(a, b api.Device) int { return strings.Compare(a.Kind+a.Path, b.Kind+b.Path) })
	if out, err := run(ctx, []string{bin, "-hide_banner", "-filters"}); err == nil && hasFilter(out, api.VMAF) {
		encoders = append(encoders, api.VMAF)
	}
	return encoders, devs, nil
}

// hasFilter reports whether ffmpeg -filters output lists name.
func hasFilter(out []byte, name string) bool {
	for line := range strings.Lines(string(out)) {
		if f := strings.Fields(line); len(f) >= 2 && f[1] == name {
			return true
		}
	}
	return false
}

// parseEncoders reads ffmpeg -encoders: a legend, a line of dashes,
// then " V....D name  description" per encoder.
func parseEncoders(out []byte) []string {
	var names []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	started := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "---") {
			started = true
			continue
		}
		f := strings.Fields(line)
		if !started || len(f) < 2 || len(f[0]) != 6 {
			continue
		}
		names = append(names, f[1])
	}
	slices.Sort(names)
	return names
}

// testEncode reports whether encoder can encode a few frames on the
// default device.
func testEncode(ctx context.Context, bin, encoder string, run RunFunc) bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := run(ctx, []string{bin, "-hide_banner", "-loglevel", "error", "-nostdin",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30", "-frames:v", "5",
		"-c:v", encoder, "-f", "null", "-"})
	return err == nil
}
