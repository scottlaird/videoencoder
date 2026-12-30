package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scottlaird/videoencoder/internal/bench"
	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/master"
	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/plan"
	"github.com/scottlaird/videoencoder/internal/probe"
	"github.com/scottlaird/videoencoder/internal/progress"
	"github.com/scottlaird/videoencoder/internal/tune"
)

// tunePipeline tunes r for the pipeline named name: each stage that
// says tune: true, under its profile. A video with no pipelines in its
// config, or none named "default" when name is "", is tuned as it is.
func tunePipeline(ctx context.Context, r *config.Resolved, name string, adHoc bool, d deps) error {
	if _, ok := r.Pipelines[config.DefaultPipeline]; !ok && name == "" {
		_, err := tuneVideo(ctx, r, nil, adHoc, false, d)
		return err
	}
	p, err := r.Pipeline(name)
	if err != nil {
		return err
	}
	tuned := false
	for _, s := range p.Stages {
		if !s.Tune {
			continue
		}
		tuned = true
		rp, err := r.WithProfile(s.Profile)
		if err != nil {
			return err
		}
		if s.Profile != "" {
			fmt.Fprintf(d.stdout, "# %s: stage %s, profile %s\n", r.Name, s.Name, s.Profile)
		}
		if _, err := tuneVideo(ctx, rp, s, adHoc, false, d); err != nil {
			return fmt.Errorf("stage %s: %w", s.Name, err)
		}
	}
	if !tuned {
		return fmt.Errorf("no stage of pipeline %q says tune: true", cmp.Or(name, config.DefaultPipeline))
	}
	return nil
}

// tuneStale tunes, for each stage of p that says tune: true, the
// renditions that aren't tuned for their encoder under the stage's
// profile, and reports whether it tuned any. In a cluster the stages
// tune at once, each at its stage's priority.
func tuneStale(ctx context.Context, r *config.Resolved, p *config.Pipeline, adHoc bool, d deps) (bool, error) {
	var tuned atomic.Bool
	var work []func() error
	for i, s := range p.Stages {
		if !s.Tune {
			continue
		}
		work = append(work, func() error {
			rp, err := r.WithProfile(s.Profile)
			if err != nil {
				return fmt.Errorf("stage %s: %w", s.Name, err)
			}
			n, err := tuneVideo(master.WithPriority(ctx, -i), rp, s, adHoc, true, d)
			if n > 0 {
				tuned.Store(true)
			}
			if err != nil {
				return fmt.Errorf("stage %s: tuning: %w", s.Name, err)
			}
			return nil
		})
	}
	err := d.runAll(work)
	return tuned.Load(), err
}

// tunedFor reports whether rd's quality is tuned for t's encoder, for
// its HDR encodes if hdr is set. In a cluster, a hardware encoder's
// quality must also be tuned on a class of device some worker has.
func tunedFor(rd *config.Rendition, t *plan.Target, hdr bool, d deps) bool {
	if rd == nil || rd.TunedCodec() != t.Encoder.Codec {
		return false
	}
	if d.classes != nil && api.DeviceKind(t.Encoder.Codec) != "" && !slices.Contains(d.classes(t.Encoder.Codec), rd.TunedDevice()) {
		return false
	}
	return !hdr || rd.HDR != nil && rd.HDR.Quality != nil
}

// deviceClass is the class of device to tune hardware encoder codec
// on: the one the cluster's workers have most sessions of. It's "" for
// a software encoder.
func (d deps) deviceClass(codec string) (string, error) {
	if api.DeviceKind(codec) == "" {
		return "", nil
	}
	classes := d.classes(codec)
	if len(classes) == 0 {
		return "", fmt.Errorf("no worker can run %s", codec)
	}
	return classes[0], nil
}

// staleTunes says which of stage s's renditions in r a render would
// tune first, like "av1-1080 (not tuned for libsvtav1)". It
// looks only at SDR qualities: HDR ones depend on the sources.
func staleTunes(r *config.Resolved, s *config.Stage, d deps) ([]string, error) {
	ladder, err := plan.FromConfig(&r.Config)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, t := range ladder {
		rd := r.Renditions[t.Name]
		if !s.Matches(t.Name) || !rd.Tuned() || rd.Follows() != "" || t.Height > tune.MaxHeight || tunedFor(rd, t, false, d) {
			continue
		}
		why := "not tuned for " + t.Encoder.Codec
		if rd != nil && rd.TunedCodec() == t.Encoder.Codec {
			why = "tuned on " + cmp.Or(rd.TunedDevice(), "an unknown device") + ", which no worker has"
		}
		out = append(out, fmt.Sprintf("%s (%s)", t.Name, why))
	}
	return out, nil
}

// sidecarMu keeps stages that tune at once from writing a sidecar at
// the same time.
var sidecarMu sync.Mutex

// tuneVideo searches for r's rendition qualities on a sample and writes
// them into its sidecar. Bitrates are written for renditions whose
// encoder caps bitrate, since there the bitrate sets the cap.
//
// SDR and HDR renditions are tuned apart, each on its own source: SDR
// on the SDR source, HDR (written as hdr.quality) on the HDR one. With
// only an HDR source, SDR-only encoders' renditions are tuned on it,
// tone-mapped as a render would make them.
//
// With a stage, only its renditions are tuned. Qualities are written
// for r's profile, if it has one. With stale, renditions already tuned
// for their encoder are left alone, and progress names the stage's
// tune tasks "<stage>:tune/...". It returns how many renditions it
// tuned.
func tuneVideo(ctx context.Context, r *config.Resolved, stage *config.Stage, adHoc, stale bool, d deps) (int, error) {
	prefix := ""
	if stale && stage != nil {
		prefix = stage.Name + ":tune/"
	}
	var vds []probe.VideoData
	for _, l := range r.SourceLabels() {
		vd, err := d.prober.Probe(ctx, r.Sources[l])
		if err != nil {
			return 0, err
		}
		vds = append(vds, vd)
	}
	sdr, hdr := toneSources(vds)
	hasSDR := vds[sdr].Tone() != probe.HDR

	ladder, err := plan.FromConfig(&r.Config)
	if err != nil {
		return 0, err
	}
	type pass struct {
		label   string
		vd      probe.VideoData
		targets plan.Targets
	}
	var srcs []int
	if hasSDR {
		srcs = append(srcs, sdr)
	}
	if hdr >= 0 {
		srcs = append(srcs, hdr)
	}
	var passes []pass
	reported := map[string]bool{}
	for _, i := range srcs {
		p := pass{label: r.SourceLabels()[i], vd: vds[i]}
		isHDR := vds[i].Tone() == probe.HDR
		for _, t := range ladder.Filter(vds[i]) {
			if stage != nil && !stage.Matches(t.Name) {
				continue
			}
			rd := r.Renditions[t.Name]
			skip := ""
			switch {
			case isHDR && hasSDR && t.Encoder.SDROnly:
				continue // tuned on the SDR source
			case isHDR && t.Encoder.SDROnly && !t.Encoder.ToneMaps():
				continue // not made
			case rd.Follows() != "":
				skip = "follows " + rd.Follows()
			case !rd.Tuned():
				skip = fmt.Sprintf("quality %-5g kept: tune: false", t.Quality)
			case t.Height > tune.MaxHeight:
				skip = fmt.Sprintf("quality %-5g kept: taller than %dp", t.Quality, tune.MaxHeight)
			case stale && tunedFor(rd, t, isHDR && !t.Encoder.SDROnly, d):
				continue // already tuned
			default:
				p.targets = append(p.targets, t)
				continue
			}
			if !reported[t.Name] && !stale {
				reported[t.Name] = true
				fmt.Fprintf(d.stdout, "#   %-10s %s\n", t.Name, skip)
				progress.SkipTask(ctx, r.Name, tune.TaskName(t, isHDR), strings.TrimSpace(strings.Join(strings.Fields(skip), " ")))
			}
		}
		if len(p.targets) > 0 {
			passes = append(passes, p)
		}
	}
	if len(passes) == 0 {
		return 0, nil
	}

	if err := os.MkdirAll(r.Outdir, 0o755); err != nil {
		return 0, err
	}
	work, err := os.MkdirTemp(r.Outdir, ".tune-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(work)
	version, err := bench.FFmpegVersion(ctx)
	if err != nil {
		return 0, err
	}
	tu := &tune.Tuner{
		Exec: d.exec, Prober: d.prober, Threads: 4, Jobs: r.TuneJobs(),
		Results:       filepath.Join(r.Outdir, tune.ResultsFile),
		FFmpegVersion: version,
		Chains:        d.chains,
		TaskPrefix:    prefix,
	}
	if d.classes != nil {
		tu.DeviceClass = d.deviceClass
	}
	if d.chains != nil {
		// Every search at once: the cluster's queue decides how many
		// trials run.
		tu.Jobs = maxSearches
	}

	date := time.Now().Format(time.DateOnly)
	var updates []config.RenditionUpdate
	// Each pass tunes one source. On a cluster they all run at once, so
	// one source's slowest search doesn't hold up the next source's;
	// the queue decides what runs. Here, one after another.
	tuned := make([][]tune.Result, len(passes))
	tuneErrs := make([]error, len(passes))
	tunePass := func(i int) {
		p := passes[i]
		// Each pass has its own scratch directory, since references are
		// named by height alone.
		pw := filepath.Join(work, p.label)
		slog.Info("Tuning", "video", r.Name, "source", p.label, "renditions", len(p.targets), "jobs", tu.Jobs)
		tuned[i], tuneErrs[i] = tu.Tune(ctx, r, r.Sources[p.label], p.vd, p.targets, pw)
	}
	if d.chains != nil {
		var wg sync.WaitGroup
		for i := range passes {
			wg.Go(func() { tunePass(i) })
		}
		wg.Wait()
	} else {
		for i := range passes {
			if tunePass(i); tuneErrs[i] != nil {
				break
			}
		}
	}
	if err := errors.Join(tuneErrs...); err != nil {
		return 0, err
	}
	for pi, p := range passes {
		results := tuned[pi]
		var ranges []string
		for _, tr := range r.Tune.Ranges {
			ranges = append(ranges, tr.String())
		}
		fmt.Fprintf(d.stdout, "# %s: tuned on %s of %s\n", r.Name, strings.Join(ranges, " and "), p.label)
		for i, res := range results {
			u := config.RenditionUpdate{Name: res.Rendition, Quality: res.Quality, HDR: res.HDR, TunedFor: strings.TrimSpace(p.targets[i].Encoder.Codec + " " + res.Device), Profile: r.Profile}
			if p.targets[i].Encoder.CapBitrate {
				u.Bitrate = tune.FormatBitrate(res.Bitrate)
			}
			metric := "VMAF"
			if res.Model != "" {
				metric = res.Model
			}
			switch {
			case res.Interpolated:
				u.Comment = fmt.Sprintf("interpolated by tune %s for %s %g", date, metric, res.Target)
			case res.Outcome == bench.Found:
				u.Comment = fmt.Sprintf("tuned %s: %s %.1f (target %g)", date, metric, res.VMAF, res.Target)
			default:
				u.Comment = fmt.Sprintf("tuned %s: %s %.1f, target %g out of range (%s)", date, metric, res.VMAF, res.Target, res.Outcome)
			}
			updates = append(updates, u)
			name := res.Rendition
			if res.HDR {
				name += " hdr"
			}
			fmt.Fprintf(d.stdout, "#   %-14s quality %-5g bitrate %-6s %s\n", name, res.Quality, tune.FormatBitrate(res.Bitrate), u.Comment)
		}
	}

	var sources map[string]string
	if adHoc {
		sources = map[string]string{}
		for l, p := range r.Sources {
			if rel, err := filepath.Rel(r.Dir, p); err == nil {
				p = rel
			}
			sources[l] = p
		}
	}
	sidecar := filepath.Join(r.Dir, r.Name+config.SidecarSuffix)
	sidecarMu.Lock()
	err = config.UpdateSidecar(sidecar, sources, updates)
	sidecarMu.Unlock()
	if err != nil {
		return 0, err
	}
	fmt.Fprintf(d.stdout, "# wrote %s\n", sidecar)
	return len(updates), nil
}

// maxSearches is how many searches a cluster's tune runs at once.
const maxSearches = 64
