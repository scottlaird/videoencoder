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

	"github.com/scottlaird/videoencoder/internal/cluster/master"
	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
	"github.com/scottlaird/videoencoder/internal/pack"
	"github.com/scottlaird/videoencoder/internal/progress"
	"github.com/scottlaird/videoencoder/internal/state"
)

// usesPipeline reports whether rendering r with pipeline name runs
// stages: whether the config defines that pipeline. Without one, the
// implied single stage is today's render, with its slots unchanged.
func usesPipeline(r *config.Resolved, name string) (*config.Pipeline, bool, error) {
	p, err := r.Pipeline(name)
	if err != nil {
		return nil, false, err
	}
	_, defined := r.Pipelines[cmp.Or(name, config.DefaultPipeline)]
	return p, defined, nil
}

// stageRun is one stage of a pipeline, as a render runs it.
type stageRun struct {
	stage *config.Stage
	index int
	pref  int
	r     *config.Resolved // with the stage's profile
	// b holds the stage's rendition jobs, whose slots start
	// "<stage>:"; its sources and manifest are the video's.
	b *built
	// decisions say what the render does with each job.
	decisions map[*ffmpeg.Job]decision
}

// decision is what a render does with one rendition job of a stage.
type decision struct {
	build  bool
	reason string // why it's built, or why not
}

// planStages prepares each stage of p for r: its profile applied and
// its renditions planned on base's sources. base keeps the video's
// audio, posters and thumbnails, which every stage shares; its own
// renditions are dropped.
func planStages(r *config.Resolved, p *config.Pipeline, base *built) ([]*stageRun, error) {
	base.targets, base.perSource = nil, nil
	var stages []*stageRun
	for i, s := range p.Stages {
		rs, err := r.WithProfile(s.Profile)
		if err != nil {
			return nil, fmt.Errorf("stage %s: %w", s.Name, err)
		}
		b := &built{
			vd: base.vd, sources: base.sources, vds: base.vds,
			manifest: base.manifest, desc: map[*ffmpeg.Job]string{},
		}
		if err := b.addRenditions(rs, s.Name+":", s.Matches); err != nil {
			return nil, fmt.Errorf("stage %s: %w", s.Name, err)
		}
		stages = append(stages, &stageRun{stage: s, index: i, pref: s.Pref(i), r: rs, b: b})
	}
	return stages, nil
}

// decide sets what the render does with each stage's renditions:
//
//   - A job forced by rebuild is built.
//   - One whose slot already holds an existing encode from a stage
//     with a higher preference isn't, unless it's keep: all: the
//     stream would keep the other.
//   - One an earlier stage builds too, with the same settings, isn't
//     built twice.
//   - Otherwise it's built if its output is missing.
func decide(d deps, stages []*stageRun, rebuild string) {
	// The encodes that exist, by stream slot.
	type have struct {
		pref int
		name string
	}
	existing := map[string][]have{}
	for _, st := range stages {
		for _, js := range st.b.perSource {
			for _, j := range js {
				if _, err := os.Stat(j.Result()); err == nil {
					existing[st.b.info[j].slot] = append(existing[st.b.info[j].slot], have{st.pref, st.stage.Name})
				}
			}
		}
	}
	building := map[string]string{} // output → stage
	for _, st := range stages {
		st.decisions = map[*ffmpeg.Job]decision{}
		for _, js := range st.b.perSource {
			for _, j := range js {
				info := st.b.info[j]
				var dec decision
				_, statErr := os.Stat(j.Result())
				exists := statErr == nil
				better := ""
				for _, h := range existing[info.slot] {
					if h.pref > st.pref && h.name != st.stage.Name {
						better = h.name
					}
				}
				switch {
				case d.forced(rebuild, j):
					dec = decision{true, "forced"}
				case better != "" && !info.keep && !exists:
					dec = decision{false, "stage " + better + "'s encode is preferred"}
				case building[j.Result()] != "":
					dec = decision{false, "built by stage " + building[j.Result()]}
				default:
					reason := st.b.manifest.Explain(j.Slot, j.Key, j.Source, exists)
					dec = decision{reason != state.UpToDate, cmp.Or(reason, "up to date")}
				}
				if dec.build {
					building[j.Result()] = st.stage.Name
				}
				st.decisions[j] = dec
			}
		}
	}
}

// renderPipeline builds r's stream with pipeline p: each stage's
// renditions under its profile, the stream packaged, and published,
// after each stage. Stages run one after another here; in a cluster
// they overlap, each at a lower priority than the one before, except
// where a stage waits for another with after.
func renderPipeline(ctx context.Context, r *config.Resolved, d deps, p *config.Pipeline, o options) error {
	base, err := prepare(ctx, r, d)
	if err != nil {
		return err
	}
	stages, err := planStages(r, p, base)
	if err != nil {
		return err
	}
	if o.only != "" {
		if err := restrictStages(base, stages, o.only); err != nil {
			return err
		}
	}
	decide(d, stages, o.rebuild)
	publishing := o.publish && o.only == "" && len(r.Publish.To) > 0

	// Report everything up front, so the whole job is visible.
	for _, st := range stages {
		for _, js := range st.b.perSource {
			for _, j := range js {
				if dec := st.decisions[j]; dec.build {
					progress.QueueTask(ctx, r.Name, j.Slot, dec.reason)
				} else {
					progress.SkipTask(ctx, r.Name, j.Slot, dec.reason)
				}
			}
		}
	}
	var aux []string
	if base.audio != nil {
		aux = append(aux, "audio")
	}
	if base.thumbs != nil {
		aux = append(aux, "thumbnails")
	}
	isFiles := r.Output == config.OutputFiles
	if !isFiles {
		aux = append(aux, "posters")
	}
	if len(base.gainmaps) > 0 {
		aux = append(aux, "gain maps")
	}
	for _, s := range aux {
		progress.QueueTask(ctx, r.Name, s, "")
	}
	if o.only == "" {
		for _, st := range stages {
			progress.QueueTask(ctx, r.Name, packageTask(r)+" "+st.stage.Name, "")
			if publishing && st.stage.Publishes() {
				progress.QueueTask(ctx, r.Name, "publish "+st.stage.Name, "")
			}
		}
	}

	auxDone := make(chan struct{})
	runAux := func() error {
		var work []func() error
		if base.audio != nil {
			work = append(work, func() error {
				return step(ctx, r.Name, "audio", func() error {
					return ffmpeg.RunIfNeeded(ctx, d.runner, base.manifest, base.audio, d.forced(o.rebuild, base.audio))
				})
			})
		}
		if base.thumbs != nil {
			work = append(work, func() error {
				return step(ctx, r.Name, "thumbnails", func() error {
					return ffmpeg.RunIfNeeded(ctx, d.runner, base.manifest, base.thumbs, d.forced(o.rebuild, base.thumbs))
				})
			})
		}
		if !isFiles {
			work = append(work, func() error {
				return step(ctx, r.Name, "posters", func() error { return runPosters(ctx, d, base, o.rebuild) })
			})
		}
		if err := d.runAll(work); err != nil {
			return err
		}
		if len(base.gainmaps) > 0 {
			if err := step(ctx, r.Name, "gain maps", func() error { return buildGainMaps(ctx, d, base, o.rebuild) }); err != nil {
				return fmt.Errorf("making gain-mapped posters: %w", err)
			}
		}
		close(auxDone)
		return nil
	}

	done := make([]chan struct{}, len(stages))
	for i := range done {
		done[i] = make(chan struct{})
	}
	var packaging sync.Mutex
	runStage := func(ctx context.Context, st *stageRun) error {
		if after := st.stage.After; after != "" {
			i := slices.IndexFunc(stages, func(s *stageRun) bool { return s.stage.Name == after })
			select {
			case <-done[i]:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := runStageEncodes(master.WithPriority(ctx, -st.index), r, d, st); err != nil {
			return fmt.Errorf("stage %s: %w", st.stage.Name, err)
		}
		close(done[st.index])
		if o.only != "" {
			return nil
		}
		select {
		case <-auxDone:
		case <-ctx.Done():
			return ctx.Err()
		}
		packaging.Lock()
		defer packaging.Unlock()
		if err := step(ctx, r.Name, packageTask(r)+" "+st.stage.Name, func() error { return packagePipeline(ctx, r, d, base, stages) }); err != nil {
			return fmt.Errorf("stage %s: packaging: %w", st.stage.Name, err)
		}
		if publishing && st.stage.Publishes() {
			return publishTask(ctx, r, o.prune, "publish "+st.stage.Name)
		}
		return nil
	}

	if d.cluster == nil {
		if err := runAux(); err != nil {
			return err
		}
		for _, st := range stages {
			if err := runStage(ctx, st); err != nil {
				return err
			}
		}
	} else {
		g, gctx := newGroup(ctx)
		g.Go(runAux)
		for _, st := range stages {
			g.Go(func() error { return runStage(gctx, st) })
		}
		if err := g.Wait(); err != nil {
			return err
		}
	}
	if o.only != "" {
		slog.Info("Built only matching outputs; the stream is unchanged", "video", r.Name, "only", o.only)
	}
	return nil
}

// runStageEncodes builds st's renditions that its decisions say to,
// one batch per source, split over workers in a cluster.
func runStageEncodes(ctx context.Context, r *config.Resolved, d deps, st *stageRun) error {
	b := st.b
	var work []func() error
	for i, js := range b.perSource {
		batch := &ffmpeg.Batch{Manifest: b.manifest}
		for _, j := range js {
			if !st.decisions[j].build {
				continue
			}
			if st.decisions[j].reason == "forced" {
				batch.Add(j)
			} else {
				batch.Jobs = append(batch.Jobs, j)
				j.Reason = st.decisions[j].reason
			}
		}
		if len(batch.Jobs) == 0 {
			continue
		}
		for _, sub := range d.splitBatch(ctx, batch, b.vds[i]) {
			work = append(work, func() error {
				details := make([]string, len(sub.Jobs))
				for k, j := range sub.Jobs {
					details[k] = fmt.Sprintf("%s · with %d others from %s", j.Reason, len(sub.Jobs)-1, b.sources[i].Label)
					progress.StartTask(ctx, r.Name, j.Slot, details[k])
				}
				sub.Duration = b.vds[i].Duration
				sub.Progress = encodeProgress(ctx, r.Name, b.sources[i].Label, sub.Jobs, details)
				err := sub.Run(ctx, d.runner)
				for _, j := range sub.Jobs {
					progress.FinishTask(ctx, r.Name, j.Slot, j.Reason, err)
				}
				if err != nil {
					return fmt.Errorf("encoding %q: %w", b.sources[i].Path, err)
				}
				return nil
			})
		}
	}
	return d.runAll(work)
}

// candidate is an encode that exists, which the stream may use.
type candidate struct {
	st   *stageRun
	j    *ffmpeg.Job
	info rendition
	size int64
}

// chooseEncodes picks the stream's encodes from every stage's existing
// outputs: in each slot, the one from the stage with the highest
// preference, the smaller file on a tie, plus every keep: all encode.
// The rest lose their slots.
func chooseEncodes(stages []*stageRun) (chosen, lost []candidate) {
	bySlot := map[string][]candidate{}
	for _, st := range stages {
		for _, js := range st.b.perSource {
			for _, j := range js {
				fi, err := os.Stat(j.Result())
				if err != nil {
					continue
				}
				info := st.b.info[j]
				bySlot[info.slot] = append(bySlot[info.slot], candidate{st, j, info, fi.Size()})
			}
		}
	}
	for _, cs := range bySlot {
		best := -1
		for i, c := range cs {
			if c.info.keep {
				continue
			}
			if best < 0 || c.st.pref > cs[best].st.pref || (c.st.pref == cs[best].st.pref && c.size < cs[best].size) {
				best = i
			}
		}
		for i, c := range cs {
			if i == best || c.info.keep {
				chosen = append(chosen, c)
			} else {
				lost = append(lost, c)
			}
		}
	}
	slices.SortFunc(chosen, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(a.info.source, b.info.source), strings.Compare(a.info.slot, b.info.slot), cmp.Compare(a.st.index, b.st.index))
	})
	return chosen, lost
}

// packagePipeline packages the stream from the encodes chooseEncodes
// picks, then forgets, and deletes, the encodes that lost their slots
// and the outputs no stage plans any more.
func packagePipeline(ctx context.Context, r *config.Resolved, d deps, base *built, stages []*stageRun) error {
	chosen, lost := chooseEncodes(stages)
	var files []string
	var mpd string
	if r.Output == config.OutputFiles {
		placed := make([]placement, len(chosen))
		for i, c := range chosen {
			placed[i] = placement{c.j, c.info.file}
		}
		var err error
		if files, err = placeFiles(r, base.sources, placed); err != nil {
			return err
		}
		mpd = r.Streamdir
	} else {
		if len(chosen) == 0 {
			return fmt.Errorf("no stage has built any rendition yet")
		}
		var err error
		if mpd, files, err = packageStream(ctx, r, d, base, chosen); err != nil {
			return err
		}
	}

	// An encode a stage didn't build itself, because an earlier stage
	// built the same file, is recorded in its slot too, so the file is
	// kept while either slot holds it.
	var errs []error
	for _, c := range chosen {
		if !base.manifest.Holds(c.j.Slot, filepath.Base(c.j.Result())) {
			errs = append(errs, base.manifest.Record(c.j.Slot, state.Entry{Key: c.j.Key, Output: filepath.Base(c.j.Result()), Source: c.j.Source, Args: c.j.Cmdline()}))
		}
	}
	var keep []string
	for _, j := range base.all() {
		keep = append(keep, j.Slot)
	}
	for _, g := range base.gainmaps {
		keep = append(keep, g.Slot)
	}
	for _, st := range stages {
		for _, js := range st.b.perSource {
			for _, j := range js {
				if !slices.ContainsFunc(lost, func(c candidate) bool { return c.j == j }) {
					keep = append(keep, j.Slot)
				}
			}
		}
	}
	for _, c := range lost {
		slog.Info("Dropping an encode that lost its slot", "video", r.Name, "slot", c.j.Slot, "output", filepath.Base(c.j.Result()))
	}
	errs = append(errs,
		base.manifest.SetStream(r.Streamdir, files),
		base.manifest.Prune(keep),
		base.manifest.Save(),
	)
	if err := errors.Join(errs...); err != nil {
		return err
	}
	slog.Info("Packaged", "video", r.Name, "to", mpd, "encodes", len(chosen))
	return nil
}

// restrictStages limits base and stages to the outputs only matches.
func restrictStages(base *built, stages []*stageRun, only string) error {
	n := 0
	if base.restrict(only) == nil {
		n++
	}
	for _, st := range stages {
		for i, js := range st.b.perSource {
			st.b.perSource[i] = slices.DeleteFunc(slices.Clone(js), func(j *ffmpeg.Job) bool { return !matches(only, j.Slot) })
			n += len(st.b.perSource[i])
		}
	}
	if n == 0 {
		return fmt.Errorf("--only %q matches no outputs", only)
	}
	return nil
}

// packageStream packages a stream from the chosen encodes, with its
// thumbnails, posters and copied sources, and returns its manifest and
// files.
func packageStream(ctx context.Context, r *config.Resolved, d deps, base *built, chosen []candidate) (string, []string, error) {
	var videos []string
	for _, c := range chosen {
		if !slices.Contains(videos, c.j.Result()) {
			videos = append(videos, c.j.Result())
		}
	}
	audio := ""
	if base.audio != nil {
		audio = base.audio.Output
	}
	p := &pack.Packager{Runner: d.runner, Prober: d.prober, Segment: r.Segment()}
	mpd, files, err := p.Package(ctx, r.Streamdir, videos, audio)
	if err != nil {
		return "", nil, err
	}
	if base.thumbs != nil {
		thumbFiles, err := publishThumbnails(r, base)
		if err != nil {
			return "", nil, fmt.Errorf("adding seek thumbnails: %w", err)
		}
		files = append(files, thumbFiles...)
	}
	sdr, _ := toneSources(base.vds)
	posterFiles, err := publishPosters(r.Streamdir, r.Poster.Offset, base.vds[sdr].Width, base.posters, base.gainmaps)
	if err != nil {
		return "", nil, fmt.Errorf("publishing posters: %w", err)
	}
	files = append(files, posterFiles...)
	if r.CopySources {
		srcFiles, err := copySources(r.Streamdir, base.sources)
		if err != nil {
			return "", nil, err
		}
		files = append(files, srcFiles...)
	}
	return mpd, files, nil
}
