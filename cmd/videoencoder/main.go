// Command videoencoder turns videos into DASH/HLS streams, rebuilding
// only renditions whose source or settings changed.
//
//	videoencoder [flags] [dir | name.video.yaml ...]
//	videoencoder [flags] video.mov [other-version.mov ...]
//	videoencoder plan [flags] [same arguments]
//	videoencoder publish [flags] [same arguments]
//	videoencoder tune [flags] [same arguments]
//	videoencoder help [command]
//
// With directories (default "."), it renders every video defined under
// them by a <name>.video.yaml sidecar or a videos: entry in a
// videoencoder.yaml. With media files, they are versions of one video
// (e.g. HDR and SDR), all offered in one stream; audio comes from the
// first, posters from the first of each tone, and seek thumbnails from
// the first SDR one. "plan" prints each video's merged config, with
// where each value came from, and which renditions would be rebuilt.
// After rendering, the stream is published to the config's publish.to
// targets; "publish" does only that, for streams already rendered.
// "tune" encodes a short sample of each video to find the quality
// setting each rendition needs to reach a target VMAF, and writes the
// results into the video's sidecar.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/scottlaird/videoencoder/internal/bench"
	"github.com/scottlaird/videoencoder/internal/cluster/master"
	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
	"github.com/scottlaird/videoencoder/internal/pack"
	"github.com/scottlaird/videoencoder/internal/plan"
	"github.com/scottlaird/videoencoder/internal/probe"
	"github.com/scottlaird/videoencoder/internal/progress"
	"github.com/scottlaird/videoencoder/internal/state"
	"github.com/scottlaird/videoencoder/internal/tui"
	"github.com/scottlaird/videoencoder/internal/videolock"
)

type options struct {
	goal       string // the cluster goal this run is, on a master
	mode       string // "render", "plan", "publish" or "tune"
	publish    bool   // publish after rendering
	prune      bool
	rebuild    string // glob over slots, such as "*/av1-*"
	only       string // glob over slots: build just these, without packaging
	pipeline   string // "" for the default
	globalPath string
	tui        string // "auto", "on" or "off"
	local      bool   // run here even if this host is a cluster client
	overrides  map[string]any
	paths      []string
}

func parseArgs(args []string, stderr io.Writer) (options, error) {
	o := options{mode: "render", overrides: map[string]any{}}
	help := false
	if len(args) > 0 && args[0] == "help" {
		help, args = true, args[1:]
	}
	if len(args) > 0 && slices.Contains([]string{"plan", "publish", "tune"}, args[0]) {
		o.mode, args = args[0], args[1:]
	} else if len(args) > 0 && args[0] == "encode" {
		args = args[1:] // the same as no command: render
	}
	fs := flag.NewFlagSet("videoencoder", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printUsage(stderr, fs, o.mode, o.mode == "render") }
	fs.StringVar(&o.globalPath, "config", config.DefaultGlobalPath(), "global config file")
	fs.BoolVar(&o.publish, "publish", true, "publish to the publish.to targets after rendering")
	fs.BoolVar(&o.prune, "prune", false, "when publishing, delete objects that are no longer part of the stream")
	to := fs.String("to", "", "override publish.to: comma-separated target names")
	fs.StringVar(&o.rebuild, "rebuild", "", `rebuild matching outputs even if up to date: "*" for all, "av1-*", "hdr/h264-1080", "audio", "poster/*"`)
	fs.StringVar(&o.only, "only", "", `build only matching outputs, as --rebuild matches them, and skip packaging and publishing: "hdr/av1-2160"`)
	outdir := fs.String("outdir", "", "override outdir: directory for intermediate renditions")
	streamdir := fs.String("streamdir", "", "override streamdir: directory for the finished stream")
	thumbnails := fs.Bool("thumbnails", true, "override thumbnails.enabled: add seek thumbnails to the stream")
	fs.StringVar(&o.tui, "tui", "auto", `show progress in a terminal UI: "auto" when stderr is a terminal, "on" or "off"`)
	fs.StringVar(&o.pipeline, "pipeline", "", `the pipeline to run, from the config's pipelines (default "default")`)
	fs.BoolVar(&o.local, "local", false, "render on this host even if it's a cluster client (has client.yaml)")
	jobs := fs.Int("jobs", 0, "override tune.jobs: anchor searches tune runs at once (0 for one per 8 CPU threads)")
	if help {
		switch {
		case len(args) == 0:
		case args[0] == "render":
			o.mode = "render"
			printUsage(stderr, fs, o.mode, false)
			return o, flag.ErrHelp
		default:
			return o, fmt.Errorf("help: no command %q; the commands are plan, publish and tune", args[0])
		}
		printUsage(stderr, fs, o.mode, o.mode == "render")
		return o, flag.ErrHelp
	}
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if err := checkFlags(fs, o.mode); err != nil {
		return o, err
	}
	if !slices.Contains([]string{"auto", "on", "off"}, o.tui) {
		return o, fmt.Errorf(`--tui: want "auto", "on" or "off", not %q`, o.tui)
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "outdir":
			o.overrides["outdir"] = absOrSame(*outdir)
		case "streamdir":
			o.overrides["streamdir"] = absOrSame(*streamdir)
		case "thumbnails":
			o.overrides["thumbnails"] = map[string]any{"enabled": *thumbnails}
		case "jobs":
			o.overrides["tune"] = map[string]any{"jobs": *jobs}
		case "to":
			names := []string{}
			for _, n := range strings.Split(*to, ",") {
				if n = strings.TrimSpace(n); n != "" {
					names = append(names, n)
				}
			}
			o.overrides["publish"] = map[string]any{"to": names}
		}
	})
	o.paths = fs.Args()
	if len(o.paths) == 0 {
		o.paths = []string{"."}
	}
	return o, nil
}

// absOrSame makes a command-line path absolute, since config paths are
// otherwise relative to each video's directory, not the working
// directory.
func absOrSame(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

type deps struct {
	runner ffmpeg.Runner
	// local, if set, runs commands that must run on this host rather
	// than wherever runner sends them: ones that read and write its own
	// scratch files, such as a gain map's frames. Unset, runner does.
	local ffmpeg.Runner
	exec  bench.Executor // for measured commands: tune's encodes and scorings
	// chains, if set, runs tune's references and trials, on a cluster's
	// workers; otherwise they run here, with exec.
	chains ffmpeg.ChainRunner
	// classes, if set, lists the classes of device the cluster's workers
	// can run a hardware encoder on (see master.DeviceClasses), so tune
	// pins hardware encoders to one.
	classes func(codec string) []string
	prober  probe.Prober
	stdout  io.Writer
	paths   config.Paths // this host's logical roots
	// rebuiltSince, if set, is when the run's --rebuild was first
	// asked for; outputs written since then count as rebuilt.
	rebuiltSince time.Time
	// cluster, if set, is the master that runner sends tasks to. A
	// video's encodes, audio and posters then run at once, on as many
	// workers as are free, and big ladders are split into batches.
	cluster splitter
	// after collects the delivery commands that wait for the run's last
	// video. run sets it.
	after *deliveries
}

// splitter divides a source's stale renditions into batches: a
// *master.Master.
type splitter interface {
	Split(ctx context.Context, s master.Stage) [][]int
}

// item is one video to process, with the loader for its config.
type item struct {
	loader config.Loader
	video  config.Video
	adHoc  bool // given as media files, not defined by config
}

// items resolves the command-line paths into videos. Directories and
// sidecars are searched for configured videos; any other files are
// sources of one ad hoc video.
func items(paths []string, base config.Loader) ([]item, error) {
	var out []item
	var files []string
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !st.IsDir() && !strings.HasSuffix(p, config.SidecarSuffix) {
			files = append(files, p)
			continue
		}
		found, err := config.Discover(p)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			slog.Warn("No videos defined", "path", p)
		}
		for _, v := range found {
			out = append(out, item{loader: base, video: v})
		}
	}
	if len(files) > 0 {
		v, sources, err := config.AdHoc(files)
		if err != nil {
			return nil, err
		}
		l := base
		l.Overrides = maps.Clone(base.Overrides)
		maps.Copy(l.Overrides, sources)
		out = append(out, item{loader: l, video: v, adHoc: true})
	}
	return out, nil
}

func run(ctx context.Context, o options, d deps) error {
	paths, err := config.LoadPaths(o.globalPath)
	if err != nil {
		return err
	}
	d.paths = paths
	args := make([]string, len(o.paths))
	for i, p := range o.paths {
		if args[i], err = paths.Resolve(p); err != nil {
			return err
		}
	}
	its, err := items(args, config.Loader{GlobalPath: o.globalPath, Overrides: o.overrides})
	if err != nil {
		return err
	}
	for _, it := range its {
		progress.QueueVideo(ctx, it.video.Name)
	}
	// One video's failure, such as an unreadable source, doesn't stop
	// the others.
	d.after = &deliveries{}
	atOnce := 1
	if d.cluster != nil {
		atOnce = clusterVideos
	}
	errs := eachVideo(ctx, its, atOnce, func(it item) error {
		progress.StartVideo(ctx, it.video.Name)
		err := runOne(ctx, o, d, it)
		progress.FinishVideo(ctx, it.video.Name, err)
		if err != nil {
			return fmt.Errorf("%s: %w", it.video.Name, err)
		}
		return nil
	})
	if ctx.Err() != nil {
		return errors.Join(errs...)
	}
	if err := d.after.run(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// clusterVideos is how many of a goal's videos are worked on at once.
// It's meant to be more than the workers can run, so that the master's
// queue always has something for one that's free; the queue is first in,
// first out, so the earlier videos still finish first.
const clusterVideos = 24

// eachVideo calls f for each of its, in order, atOnce of them at a time,
// and returns their errors in the same order. It starts no more once ctx
// is done.
func eachVideo(ctx context.Context, its []item, atOnce int, f func(item) error) []error {
	errs := make([]error, len(its))
	slots := make(chan struct{}, atOnce)
	var wg sync.WaitGroup
	for i, it := range its {
		slots <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			errs[i] = f(it)
		})
	}
	wg.Wait()
	return errs
}

// runOne does o.mode's work for one video.
func runOne(ctx context.Context, o options, d deps, it item) (err error) {
	r, err := it.loader.Load(it.video)
	if err != nil {
		return err
	}
	if o.mode == "plan" {
		return printPlan(ctx, r, d, o)
	}
	// Everything else writes the video's outputs or sidecar, so only
	// one process, here or on another host, may do it at a time.
	lock, err := videolock.AcquireFor(videolock.Path(it.video.Dir, it.video.Name), o.mode, o.goal)
	if err != nil {
		return err
	}
	defer func() {
		if rerr := lock.Release(); err == nil {
			err = rerr
		}
	}()
	switch o.mode {
	case "publish":
		return publishTask(ctx, r, d.after, o.prune, "publish")
	case "tune":
		return tunePipeline(ctx, r, o.pipeline, it.adHoc, d)
	}
	if o.publish && o.only == "" {
		// Before encoding anything, check that publishing can work.
		if err := r.CheckDelivery(); err != nil {
			return err
		}
	}
	if p, staged, err := usesPipeline(r, o.pipeline); err != nil {
		return err
	} else if staged {
		// Stages that tune first tune whatever isn't tuned for its
		// encoder, and the render then uses what they found.
		tuned, err := tuneStale(ctx, r, p, it.adHoc, d)
		if err != nil {
			return err
		}
		if tuned {
			if r, err = it.loader.Load(it.video); err != nil {
				return err
			}
			if p, _, err = usesPipeline(r, o.pipeline); err != nil {
				return err
			}
		}
		return renderPipeline(ctx, r, d, p, o)
	}
	// With --only the stream isn't updated, so there's nothing new to
	// publish.
	publishing := o.publish && o.only == "" && len(r.Publish.To) > 0
	if err := render(ctx, r, d, o.rebuild, o.only, publishing); err != nil {
		return err
	}
	if publishing {
		return publishTask(ctx, r, d.after, o.prune, "publish")
	}
	return nil
}

// publishTask publishes r as a reported task, named task.
func publishTask(ctx context.Context, r *config.Resolved, dl *deliveries, prune bool, task string) error {
	if len(r.Publish.To) == 0 {
		return nil
	}
	progress.StartTask(ctx, r.Name, task, strings.Join(r.Publish.To, ", "))
	detail, err := publishVideo(ctx, r, dl, prune, func(s string) { progress.UpdateTask(ctx, r.Name, task, s) })
	progress.FinishTask(ctx, r.Name, task, detail, err)
	return err
}

// built is everything a video's outputs are made from.
type built struct {
	vd        probe.VideoData // of the first source
	sources   []plan.Source   // in encoding order; the first supplies audio
	vds       []probe.VideoData
	perSource [][]*ffmpeg.Job // rendition jobs, in target order
	audio     *ffmpeg.Job     // nil for a silent video
	posters   []plan.Poster
	gainmaps  []plan.GainMapPoster
	thumbs    *ffmpeg.Job // nil unless thumbnails are on
	thumbSrc  int         // index of the source thumbs is taken from
	manifest  *state.Manifest
	desc      map[*ffmpeg.Job]string // for plan output
	info      map[*ffmpeg.Job]rendition
	// unmapped are the slots of renditions not made because they'd have
	// to be tone-mapped and their encoder has tone_map: false.
	unmapped []string
}

// all returns every job, in a stable order.
func (b *built) all() []*ffmpeg.Job {
	var js []*ffmpeg.Job
	for _, s := range b.perSource {
		js = append(js, s...)
	}
	if b.audio != nil {
		js = append(js, b.audio)
	}
	for _, p := range b.posters {
		js = append(js, p.Job)
	}
	if b.thumbs != nil {
		js = append(js, b.thumbs)
	}
	return js
}

// describePosters says what each of b's posters is, for plan output.
func (b *built) describePosters() {
	for _, p := range b.posters {
		b.desc[p.Job] = fmt.Sprintf("%s %dx%d from %s", p.Job.Slot, p.Width, p.Height, p.Source)
	}
}

func prepare(ctx context.Context, r *config.Resolved, d deps) (*built, error) {
	b := &built{desc: map[*ffmpeg.Job]string{}}
	for _, label := range r.SourceLabels() {
		src, err := plan.NewSource(label, r.Sources[label])
		if err != nil {
			return nil, err
		}
		vd, err := d.prober.Probe(ctx, src.Path)
		if err != nil {
			return nil, err
		}
		if off, _ := config.ParseOffset(r.Poster.Offset); r.Output != config.OutputFiles && vd.Duration > 0 && off >= vd.Duration {
			return nil, fmt.Errorf("poster.offset %s is past the end of %s (%v)", r.Poster.Offset, src.Path, vd.Duration)
		}
		src.Codec = vd.Codec
		b.sources = append(b.sources, src)
		b.vds = append(b.vds, vd)
	}
	first := b.sources[0]
	b.vd = b.vds[0]
	if err := b.addRenditions(r, "", nil); err != nil {
		return nil, err
	}
	b.warnUnused(r.Name)
	var err error
	if r.Output == config.OutputFiles {
		// A files output's encodes carry their own audio, and it has no
		// thumbnails, nor any images but a library's.
		if r.Library.Artwork {
			b.posters = artwork(r, b.sources, b.vds)
			b.describePosters()
		}
		b.manifest, err = state.Load(r.Outdir, r.Name)
		return b, err
	}
	if b.vd.HasAudio {
		b.audio = plan.AudioJob(first, r.Outdir)
	}
	b.posters, b.gainmaps = posters(r.Poster, b.sources, b.vds, r.Outdir)
	if err := checkGainMapTools(b.gainmaps); err != nil {
		return nil, err
	}
	b.describePosters()
	if r.Thumbnails.Enabled {
		// Seek thumbnails are SDR, so take them from the SDR source.
		sdr, _ := toneSources(b.vds)
		b.thumbSrc = sdr
		b.thumbs = plan.SeekThumbnailJob(r.Thumbnails, b.vds[sdr], b.sources[sdr], r.Outdir)
	}
	b.manifest, err = state.Load(r.Outdir, r.Name)
	return b, err
}

// addRenditions sets b's rendition jobs from r's ladder, fitted to b's
// sources: those whose names match accepts, or all with accepts nil.
// Each job's slot is "<source label>/<rendition>", after prefix.
func (b *built) addRenditions(r *config.Resolved, prefix string, accepts func(string) bool) error {
	ladder, err := plan.FromConfig(&r.Config)
	if err != nil {
		return err
	}
	fitted := fitLadder(ladder, b.vds)
	b.perSource, b.unmapped = nil, nil
	b.info = map[*ffmpeg.Job]rendition{}
	sdr, _ := toneSources(b.vds)
	hasSDR := b.vds[sdr].Tone() != probe.HDR
	files := map[string]string{} // file → the slot that makes it
	for i, src := range b.sources {
		hdr := b.vds[i].Tone() == probe.HDR
		var js []*ffmpeg.Job
		for _, t := range fitted[i] {
			if accepts != nil && !accepts(t.Name) {
				continue
			}
			// SDR-only encoders skip HDR sources, unless there is no
			// SDR source, in which case they tone-map it if they may.
			toneMap := t.Encoder.SDROnly && hdr
			if toneMap && hasSDR {
				continue
			}
			if toneMap && !t.Encoder.ToneMaps() {
				b.unmapped = append(b.unmapped, prefix+src.Label+"/"+t.Name)
				continue
			}
			tt := t
			if hdr && !toneMap {
				tt = t.ForHDR()
			}
			j := tt.Job(src, r.Outdir, toneMap)
			j.Slot = prefix + j.Slot
			desc := fmt.Sprintf("%s/%s %dx%d", src.Label, t.Name, t.Width, t.Height)
			if toneMap {
				desc += " tone-mapped"
			}
			tone := probe.SDR
			if hdr && !toneMap {
				tone = probe.HDR
			}
			info := rendition{
				source: i,
				tone:   tone,
				slot:   fmt.Sprintf("%s/%s-%d", src.Label, t.EncoderName, t.Height),
				keep:   r.Renditions[t.Name] != nil && r.Renditions[t.Name].Keep == config.KeepAll,
			}
			if t.File != "" {
				// A file is its own slot: stages that make the same
				// file compete for it.
				info.file = t.FileFor(src.Label, tone)
				info.slot = info.file
				if other, ok := files[info.file]; ok {
					return fmt.Errorf("%s and %s would both be %s; give their renditions different file: names, say with {source}, {tone} or {height}", other, j.Slot, info.file)
				}
				files[info.file] = j.Slot
				desc += " as " + info.file
			}
			b.desc[j] = desc
			b.info[j] = info
			js = append(js, j)
		}
		b.perSource = append(b.perSource, js)
	}
	return nil
}

// notToneMapped is why a video, or one of its renditions, is skipped
// under tone_map: false.
const notToneMapped = "the video is only in HDR, and tone_map is false"

// skipsVideo reports whether r's video is skipped: it would have
// renditions, planned in bs, but every one would have to be tone-mapped
// and none may be.
func skipsVideo(r *config.Resolved, bs ...*built) bool {
	unmapped := 0
	for _, b := range bs {
		for _, js := range b.perSource {
			if len(js) > 0 {
				return false
			}
		}
		unmapped += len(b.unmapped)
	}
	copies := r.Output == config.OutputFiles && r.CopySources
	return unmapped > 0 && !copies
}

// skipVideo records in m that r's video is skipped, deletes any earlier
// render of it, and reports task as skipped. With only, which leaves
// the stream alone, nothing is deleted.
func skipVideo(ctx context.Context, r *config.Resolved, m *state.Manifest, only, task string) error {
	slog.Info("Skipping video", "video", r.Name, "why", notToneMapped)
	if only == "" {
		if err := errors.Join(m.Skip(r.Streamdir, notToneMapped), m.Save()); err != nil {
			return err
		}
	}
	progress.SkipTask(ctx, r.Name, task, notToneMapped)
	return nil
}

// rendition is what a pipeline render needs to know of a rendition
// job: its source's index, the stream slot it fills (its source, which
// carries the dynamic range, its encoder and its height), and whether
// it's kept beside other encodes of the slot (keep: all). In a files
// output, the slot is the file's name.
type rendition struct {
	source int
	tone   probe.Tone // of the encode, once any tone mapping is done
	slot   string
	keep   bool
	file   string // in a files output, its name in streamdir
}

// forced reports whether the --rebuild glob matches j's slot, and j
// wasn't already rebuilt since d.rebuiltSince: a goal resumed after the
// master restarts doesn't rebuild what it rebuilt before.
func (d deps) forced(rebuild string, j *ffmpeg.Job) bool {
	if rebuild == "" || !matches(rebuild, j.Slot) {
		return false
	}
	if !d.rebuiltSince.IsZero() && j.Output != "" {
		if st, err := os.Stat(j.Result()); err == nil && !st.ModTime().Before(d.rebuiltSince) {
			return false
		}
	}
	return true
}

// matches reports whether glob matches slot. A glob without a "/"
// matches the part after the source label, so "av1-*" covers every
// source's AV1 renditions and "*" covers everything. A pipeline
// stage's slots start "<stage>:", which a glob matches only if it has
// a ":" too: "main/av1-2160" covers every stage's, and "full:*/av1-*"
// only the full stage's.
func matches(glob, slot string) bool {
	if stage, rest, ok := strings.Cut(slot, ":"); ok {
		if g, grest, staged := strings.Cut(glob, ":"); staged {
			if ok, _ := path.Match(g, stage); !ok {
				return false
			}
			glob = grest
		}
		slot = rest
	}
	name := slot
	if !strings.Contains(glob, "/") {
		name = path.Base(name)
	}
	ok, _ := path.Match(glob, name)
	return ok
}

// restrict drops the outputs whose slots don't match the --only glob,
// returning an error if none is left.
func (b *built) restrict(only string) error {
	drop := func(slot string) bool { return !matches(only, slot) }
	n := 0
	for i, js := range b.perSource {
		b.perSource[i] = slices.DeleteFunc(slices.Clone(js), func(j *ffmpeg.Job) bool { return drop(j.Slot) })
		n += len(b.perSource[i])
	}
	if b.audio != nil && drop(b.audio.Slot) {
		b.audio = nil
	}
	if b.thumbs != nil && drop(b.thumbs.Slot) {
		b.thumbs = nil
	}
	b.posters = slices.DeleteFunc(b.posters, func(p plan.Poster) bool { return drop(p.Job.Slot) })
	b.gainmaps = slices.DeleteFunc(b.gainmaps, func(g plan.GainMapPoster) bool { return drop(g.Slot) })
	if b.audio != nil {
		n++
	}
	if b.thumbs != nil {
		n++
	}
	if n += len(b.posters) + len(b.gainmaps); n == 0 {
		return fmt.Errorf("--only %q matches no outputs", only)
	}
	return nil
}

// render builds r's stale outputs and packages them into its stream.
// With only, it builds just the outputs that glob matches and stops
// there: packaging needs every rendition, and pruning would delete the
// ones left out. The next full render updates the stream.
// render builds r's stale outputs and packages its stream. Each output
// and step is reported as a task, queued up front so the whole job is
// visible from the start; publishing, which the caller does, is queued
// too when publishing is set.
func render(ctx context.Context, r *config.Resolved, d deps, rebuild, only string, publishing bool) error {
	b, err := prepare(ctx, r, d)
	if err != nil {
		return err
	}
	if skipsVideo(r, b) {
		return skipVideo(ctx, r, b.manifest, only, packageTask(r))
	}
	if only != "" {
		if err := b.restrict(only); err != nil {
			return err
		}
	}
	slog.Info("Source", "video", r.Name, "file", b.sources[0].Path, "video", fmt.Sprintf("%+v", b.vd))

	// Decide every source's batch first, so the encodes still to come
	// can be reported before any starts.
	var videos []string
	batches := make([]*ffmpeg.Batch, len(b.perSource))
	for i, js := range b.perSource {
		batch := &ffmpeg.Batch{Manifest: b.manifest}
		batches[i] = batch
		for _, j := range js {
			added := true
			if d.forced(rebuild, j) {
				batch.Add(j)
			} else if added, err = batch.AddIfNeeded(j); err != nil {
				return err
			}
			if added {
				progress.QueueTask(ctx, r.Name, j.Slot, j.Reason)
			} else {
				progress.SkipTask(ctx, r.Name, j.Slot, "up to date")
			}
			videos = append(videos, j.Output)
		}
	}
	// Seek thumbnails get their own ffmpeg, though it decodes the
	// source again: ffmpeg reports no progress until every output has
	// written something, and the tiled thumbnails output writes nothing
	// until a tile is full, often not until the end.
	var thumbs *ffmpeg.Batch
	if b.thumbs != nil {
		thumbs = &ffmpeg.Batch{Manifest: b.manifest}
		added := true
		if d.forced(rebuild, b.thumbs) {
			thumbs.Add(b.thumbs)
		} else if added, err = thumbs.AddIfNeeded(b.thumbs); err != nil {
			return err
		}
		if added {
			progress.QueueTask(ctx, r.Name, b.thumbs.Slot, b.thumbs.Reason)
		} else {
			progress.SkipTask(ctx, r.Name, b.thumbs.Slot, "up to date")
			thumbs = nil
		}
	}
	steps := []string{}
	if b.audio != nil {
		steps = append(steps, "audio")
	}
	isFiles := r.Output == config.OutputFiles
	if len(b.posters) > 0 {
		steps = append(steps, "posters")
	}
	if len(b.gainmaps) > 0 {
		steps = append(steps, "gain maps")
	}
	if only == "" {
		steps = append(steps, packageTask(r))
		if publishing {
			steps = append(steps, "publish")
		}
	}
	for _, s := range steps {
		progress.QueueTask(ctx, r.Name, s, "")
	}

	var work []func() error
	for i, batch := range batches {
		for _, sub := range d.splitBatch(ctx, batch, b.vds[i]) {
			if len(sub.Jobs) == 0 {
				continue
			}
			sub.Duration = b.vds[i].Duration
			work = append(work, encodeWork(ctx, d, r.Name, b.sources[i].Label, b.sources[i].Path, sub))
		}
	}
	if thumbs != nil {
		// ffmpeg reports nothing until a tile is done, but on a
		// cluster this says which worker has it.
		thumbs.Duration = b.vds[b.thumbSrc].Duration
		run := encodeWork(ctx, d, r.Name, b.sources[b.thumbSrc].Label, b.sources[b.thumbSrc].Path, thumbs)
		work = append(work, func() error {
			if err := run(); err != nil {
				return fmt.Errorf("making seek thumbnails: %w", err)
			}
			return nil
		})
	}
	audio := ""
	if b.audio != nil {
		audio = b.audio.Output
		work = append(work, func() error {
			err := step(ctx, r.Name, "audio", func() error {
				return ffmpeg.RunIfNeeded(ctx, d.runner, b.manifest, b.audio, d.forced(rebuild, b.audio))
			})
			if err != nil {
				return fmt.Errorf("extracting audio: %w", err)
			}
			return nil
		})
	}
	if len(b.posters) > 0 {
		work = append(work, func() error {
			if err := step(ctx, r.Name, "posters", func() error { return runPosters(ctx, d, b, rebuild) }); err != nil {
				return fmt.Errorf("making posters: %w", err)
			}
			return nil
		})
	}
	if err := d.runAll(work); err != nil {
		return err
	}
	if len(b.gainmaps) > 0 {
		if err := step(ctx, r.Name, "gain maps", func() error { return buildGainMaps(ctx, d, b, rebuild) }); err != nil {
			return fmt.Errorf("making gain-mapped posters: %w", err)
		}
	}
	if only != "" {
		slog.Info("Built only matching outputs; the stream is unchanged", "video", r.Name, "only", only)
		return nil
	}

	var files []string
	var mpd string
	if isFiles {
		var placed []placement
		for _, js := range b.perSource {
			for _, j := range js {
				placed = append(placed, placement{j, b.info[j]})
			}
		}
		if files, err = stepFiles(ctx, r, b, placed); err != nil {
			return err
		}
		mpd = r.Streamdir
	} else {
		progress.StartTask(ctx, r.Name, "package", "")
		p := &pack.Packager{Runner: d.runner, Prober: d.prober, Segment: r.Segment()}
		mpd, files, err = p.Package(ctx, r.Streamdir, videos, audio)
		progress.FinishTask(ctx, r.Name, "package", "", err)
		if err != nil {
			return fmt.Errorf("packaging: %w", err)
		}
		if b.thumbs != nil {
			thumbFiles, err := publishThumbnails(r, b)
			if err != nil {
				return fmt.Errorf("adding seek thumbnails: %w", err)
			}
			files = append(files, thumbFiles...)
		}
		sdr, _ := toneSources(b.vds)
		posterFiles, err := publishPosters(r.Streamdir, r.Poster.Offset, b.vds[sdr].Width, b.posters, b.gainmaps)
		if err != nil {
			return fmt.Errorf("publishing posters: %w", err)
		}
		files = append(files, posterFiles...)
		if r.CopySources {
			srcFiles, err := copySources(r.Streamdir, b.sources)
			if err != nil {
				return err
			}
			files = append(files, srcFiles...)
		}
	}

	// Only now that the new stream is complete, drop what it replaced.
	var slots []string
	for _, j := range b.all() {
		slots = append(slots, j.Slot)
	}
	for _, g := range b.gainmaps {
		slots = append(slots, g.Slot)
	}
	if err := errors.Join(
		b.manifest.SetStream(r.Streamdir, files),
		b.manifest.Prune(slots),
		b.manifest.Save(),
	); err != nil {
		return err
	}
	slog.Info("Done", "video", r.Name, "output", mpd)
	return nil
}

// progressLogEvery is how often a long encode's progress is logged.
const progressLogEvery = time.Minute

// encodeWork is the work of running batch, one ffmpeg encoding outputs
// of video from its source (label, at path). Its jobs are reported as
// tasks in one batch, named for its first job's slot: queued now, then
// started, updated as ffmpeg reports, and finished.
func encodeWork(ctx context.Context, d deps, video, label, path string, batch *ffmpeg.Batch) func() error {
	id := batch.Jobs[0].Slot
	for _, j := range batch.Jobs {
		progress.QueueBatchTask(ctx, video, j.Slot, id, j.Reason)
	}
	return func() error {
		for _, j := range batch.Jobs {
			progress.StartBatchTask(ctx, video, j.Slot, id, j.Reason)
		}
		batch.Progress = encodeProgress(ctx, video, label, id, batch.Jobs)
		err := batch.Run(ctx, d.runner)
		for _, j := range batch.Jobs {
			progress.FinishTask(ctx, video, j.Slot, j.Reason, err)
		}
		if err != nil {
			return fmt.Errorf("encoding %q: %w", path, err)
		}
		return nil
	}
}

// encodeProgress is a Batch.Progress for jobs, the outputs one ffmpeg
// encodes from video's source, reported as the tasks of batch id: how
// far it's got, where, and how long it has left, and each job's reason
// for being rebuilt only while it waits for a worker. It logs how far
// it's got every progressLogEvery.
func encodeProgress(ctx context.Context, video, source, id string, jobs []*ffmpeg.Job) func(ffmpeg.Progress) {
	var logged time.Duration
	return func(p ffmpeg.Progress) {
		st := progress.State{Text: p.String(), Waiting: p.Waiting, Worker: p.Worker, Stalled: p.Stalled > 0, FPS: p.FPS()}
		if left, ok := p.Remaining(); ok {
			st.Remaining = left
		}
		for _, j := range jobs {
			detail := ""
			if p.Waiting {
				detail = j.Reason
			}
			progress.UpdateBatchTask(ctx, video, j.Slot, id, st, detail)
		}
		if p.Elapsed-logged >= progressLogEvery {
			logged = p.Elapsed
			attrs := []any{"video", video, "source", source, "outputs", len(jobs), "percent", int(p.Fraction() * 100), "elapsed", p.Elapsed.Round(time.Second)}
			if fps := p.FPS(); fps > 0 {
				attrs = append(attrs, "fps", math.Round(fps*10)/10)
			}
			if left, ok := p.Remaining(); ok {
				attrs = append(attrs, "remaining", left.Round(time.Second))
			}
			slog.Info("Encode progress", attrs...)
		}
	}
}

// step runs f as task, part of video, reporting its start and end.
func step(ctx context.Context, video, task string, f func() error) error {
	progress.StartTask(ctx, video, task, "")
	err := f()
	progress.FinishTask(ctx, video, task, "", err)
	return err
}

// runPosters builds the stale posters, one ffmpeg per source.
func runPosters(ctx context.Context, d deps, b *built, rebuild string) error {
	batches := map[string]*ffmpeg.Batch{}
	for _, p := range b.posters {
		batch, ok := batches[p.Job.Input]
		if !ok {
			batch = &ffmpeg.Batch{Manifest: b.manifest}
			batches[p.Job.Input] = batch
		}
		if d.forced(rebuild, p.Job) {
			batch.Add(p.Job)
		} else if _, err := batch.AddIfNeeded(p.Job); err != nil {
			return err
		}
	}
	var work []func() error
	for _, src := range b.sources {
		if batch, ok := batches[src.Path]; ok {
			work = append(work, func() error { return batch.Run(ctx, d.runner) })
		}
	}
	return d.runAll(work)
}

// runAll runs each of work: one after another, stopping at the first
// error, or in a cluster all at once, letting each finish so what
// succeeds is kept for the next run.
func (d deps) runAll(work []func() error) error {
	if d.cluster == nil {
		for _, f := range work {
			if err := f(); err != nil {
				return err
			}
		}
		return nil
	}
	errs := make([]error, len(work))
	var wg sync.WaitGroup
	for i, f := range work {
		wg.Go(func() { errs[i] = f() })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// splitBatch divides batch, the stale outputs of a source described by
// vd, into the batches to run: one for each way the source is decoded,
// and in a cluster, each of those as the master splits it.
func (d deps) splitBatch(ctx context.Context, batch *ffmpeg.Batch, vd probe.VideoData) []*ffmpeg.Batch {
	var out []*ffmpeg.Batch
	for _, b := range batch.ByBase() {
		out = append(out, d.splitForCluster(ctx, b, vd)...)
	}
	return out
}

func (d deps) splitForCluster(ctx context.Context, batch *ffmpeg.Batch, vd probe.VideoData) []*ffmpeg.Batch {
	if d.cluster == nil || len(batch.Jobs) < 2 {
		return []*ffmpeg.Batch{batch}
	}
	fps := vd.FPS
	if fps <= 0 {
		fps = 30
	}
	s := master.Stage{Width: int(vd.Width), Height: int(vd.Height), Frames: vd.Duration.Seconds() * fps}
	for _, j := range batch.Jobs {
		s.Outputs = append(s.Outputs, j.Args)
	}
	var out []*ffmpeg.Batch
	for _, idx := range d.cluster.Split(ctx, s) {
		sub := &ffmpeg.Batch{Manifest: batch.Manifest}
		for _, i := range idx {
			sub.Jobs = append(sub.Jobs, batch.Jobs[i])
		}
		out = append(out, sub)
	}
	return out
}

func printPlan(ctx context.Context, r *config.Resolved, d deps, o options) error {
	only := o.only
	w := d.stdout
	if logical, ok := d.paths.Logical(r.Dir); ok {
		fmt.Fprintf(w, "# %s in %s (%s)\n", r.Name, r.Dir, logical)
	} else {
		fmt.Fprintf(w, "# %s in %s\n", r.Name, r.Dir)
	}
	merged, err := yaml.Dump(r.Merged)
	if err != nil {
		return err
	}
	w.Write(merged)

	b, err := prepare(ctx, r, d)
	if err != nil {
		return err
	}
	p, staged, err := usesPipeline(r, o.pipeline)
	if err != nil {
		return err
	}
	var stages []*stageRun
	if staged {
		if stages, err = planStages(r, p, b); err != nil {
			return err
		}
	}
	bs := []*built{b}
	if staged {
		bs = stageBuilds(stages)
	}
	if skipsVideo(r, bs...) {
		fmt.Fprintf(w, "# skipped: %s\n", notToneMapped)
		return nil
	}
	if staged {
		if only != "" {
			if err := restrictStages(b, stages, only); err != nil {
				return err
			}
		}
		decide(d, stages, o.rebuild)
	} else if only != "" {
		if err := b.restrict(only); err != nil {
			return err
		}
	}
	for _, b := range bs {
		for _, slot := range b.unmapped {
			fmt.Fprintf(w, "# not made: %s: %s\n", slot, notToneMapped)
		}
	}
	for _, st := range stages {
		fmt.Fprintf(w, "# stage %s (profile %s, preference %d", st.stage.Name, cmp.Or(st.stage.Profile, "none"), st.pref)
		if st.stage.After != "" {
			fmt.Fprintf(w, ", after %s", st.stage.After)
		}
		fmt.Fprintln(w, "):")
		if st.stage.Tune {
			stale, err := staleTunes(st.r, st.stage, d)
			if err != nil {
				return err
			}
			if len(stale) == 0 {
				fmt.Fprintln(w, "#   tune: every rendition is tuned for its encoder")
			} else {
				fmt.Fprintf(w, "#   tune first: %s; their encodes below are as they'd be untuned\n", strings.Join(stale, ", "))
			}
		}
		for _, js := range st.b.perSource {
			for _, j := range js {
				dec := st.decisions[j]
				verb := "build: "
				if !dec.build {
					verb = ""
				}
				fmt.Fprintf(w, "#   %s -> %s: %s%s\n", st.b.desc[j], filepath.Base(j.Result()), verb, dec.reason)
			}
		}
	}
	if staged {
		fmt.Fprintln(w, "# other outputs:")
	} else {
		fmt.Fprintln(w, "# outputs:")
	}
	for _, j := range b.all() {
		desc, ok := b.desc[j]
		if !ok {
			desc = j.Slot
		}
		_, err := os.Stat(j.Result())
		reason := b.manifest.Explain(j.Slot, j.Key, j.Source, err == nil)
		if reason == state.UpToDate {
			reason = "up to date"
		} else {
			reason = "build: " + reason
		}
		fmt.Fprintf(w, "#   %s -> %s: %s\n", desc, filepath.Base(j.Result()), reason)
	}
	for _, g := range b.gainmaps {
		_, err := os.Stat(g.Output)
		reason := b.manifest.Explain(g.Slot, g.Key, g.SourceID(), err == nil)
		if reason == state.UpToDate {
			reason = "up to date"
		} else {
			reason = "build: " + reason
		}
		fmt.Fprintf(w, "#   %s -> %s: %s\n", gainMapDesc(g), filepath.Base(g.Output), reason)
	}
	if r.CopySources {
		for _, src := range b.sources {
			fmt.Fprintf(w, "#   %s source -> %s: copied to the stream\n", src.Label, filepath.Base(src.Path))
		}
	}
	fmt.Fprintln(w)
	return nil
}

// clusterCommands are the commands for running and using a cluster,
// which take their own flags.
var clusterCommands = map[string]bool{"cluster": true, "master": true, "worker": true, "workers": true, "status": true, "watch": true, "cancel": true, "tasks": true}

func main() {
	if len(os.Args) > 1 && clusterCommands[os.Args[1]] {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		var err error
		switch args := os.Args[2:]; os.Args[1] {
		case "cluster":
			err = runCluster(ctx, args, os.Stdin, os.Stdout, os.Stderr)
		case "master":
			err = runMaster(ctx, args, os.Stderr)
		case "worker":
			err = runWorker(ctx, args, os.Stdout, os.Stderr)
		case "workers":
			err = runWorkers(ctx, args, os.Stdout, os.Stderr)
		case "status":
			err = runStatus(ctx, args, os.Stdout, os.Stderr)
		case "watch":
			err = runWatch(ctx, args, os.Stderr)
		case "cancel":
			err = runCancel(ctx, args, os.Stdout, os.Stderr)
		case "tasks":
			err = runTasks(ctx, args, os.Stdout, os.Stderr)
		}
		stop()
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "videoencoder %s: %v\n", os.Args[1], err)
			os.Exit(1)
		}
		return
	}
	o, err := parseArgs(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	newDeps := func(stdout, stderr io.Writer) deps {
		return deps{
			runner: ffmpeg.ExecRunner{Stdout: stderr, Stderr: stderr},
			exec:   bench.ExecExecutor{Stderr: stderr},
			prober: probe.FFProbe{},
			stdout: stdout,
		}
	}
	// plan prints its own report. Everything else shows its progress in
	// a terminal UI when it can, and otherwise logs where it is in the
	// run.
	useTUI := o.mode != "plan" && (o.tui == "on" || (o.tui == "auto" && tui.Available(os.Stderr)))
	if (o.mode == "render" || o.mode == "tune") && usingCluster(o) {
		if err := submit(ctx, o, os.Stdout, os.Stderr, useTUI); err != nil {
			fmt.Fprintln(os.Stderr, "videoencoder:", err)
			os.Exit(1)
		}
		return
	}
	switch {
	case useTUI:
		logDir := ""
		if cache, err := os.UserCacheDir(); err == nil {
			logDir = filepath.Join(cache, "videoencoder", "logs")
		}
		title := "videoencoder " + o.mode
		err = tui.Run(ctx, title, os.Stderr, os.Stdout, logDir, func(ctx context.Context, out tui.Outputs) error {
			prev := slog.Default()
			slog.SetDefault(slog.New(tui.LogHandler(out.Log)))
			defer slog.SetDefault(prev)
			return run(ctx, o, newDeps(out.Stdout, out.Log))
		})
	case o.mode != "plan":
		ctx = progress.WithReporter(ctx, &progress.LogReporter{})
		fallthrough
	default:
		err = run(ctx, o, newDeps(os.Stdout, os.Stderr))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "videoencoder:", err)
		os.Exit(1)
	}
}
