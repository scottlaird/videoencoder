package tune

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/scottlaird/videoencoder/internal/bench"
	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
	"github.com/scottlaird/videoencoder/internal/fileid"
	"github.com/scottlaird/videoencoder/internal/plan"
	"github.com/scottlaird/videoencoder/internal/probe"
	"github.com/scottlaird/videoencoder/internal/progress"
)

// Result is the tuned setting for one rendition.
type Result struct {
	Rendition    string
	Quality      float64
	Bitrate      uint64 // bits per second, rounded
	VMAF         float64
	Target       float64
	Interpolated bool
	// Outcome is the search's; for an anchor that ran out of range, the
	// quality is the range limit.
	Outcome bench.Outcome
	Encodes int // new trial encodes
	Cached  int // trials taken from the results file instead
	// Model names the VMAF model VMAF and Target are on, or is "" for
	// the built-in one.
	Model string
	// HDR is set when Quality and Bitrate are for the rendition's HDR
	// encodes (see config.RenditionHDR).
	HDR bool
	// Device is the class of device the quality was tuned on, for a
	// hardware encoder pinned by DeviceClass; "" otherwise.
	Device string
}

// Tuner runs the sample encodes and scorings.
type Tuner struct {
	Exec    bench.Executor
	Prober  probe.Prober
	Threads int // libvmaf n_threads
	// Jobs is how many anchor searches run at once; below 1 is 1.
	// Each search runs one trial encode and scoring at a time, which
	// keeps only part of a big machine busy, so running several
	// searches at once uses the rest.
	Jobs int
	// Results is a CSV file of every trial, read at the start and
	// appended to as trials finish, so a later run with a different
	// target reuses the encodes that still apply; "" keeps none.
	Results string
	// FFmpegVersion is part of each trial's key: another ffmpeg build
	// may encode differently.
	FFmpegVersion string
	// Chains, if set, runs the references and trials elsewhere, such as
	// on a cluster's workers: each reference as one command, and each
	// trial's encode and scoring together, so the encode stays where
	// it's scored. The samples are still cut here, with Exec.
	Chains ffmpeg.ChainRunner
	// DeviceClass, if set, says which class of device a hardware
	// encoder's trials run on (see ffmpeg.Chain.Pin), or "" for a
	// software encoder, whose trials run anywhere. Another device may
	// encode differently, so a hardware encoder is tuned on one class,
	// which its results name, and its trials are kept by class.
	DeviceClass func(codec string) (string, error)
	// TaskPrefix goes before the names of the tasks it reports, to tell
	// apart the tunes of a pipeline's stages.
	TaskPrefix string

	// refs are the references being made, by path, so that searches
	// that share one make it once.
	refsMu sync.Mutex
	refs   map[string]*refBuild
}

// refBuild is a reference being made: done closes when it's finished,
// and err is then its outcome.
type refBuild struct {
	done chan struct{}
	err  error
}

// Tune searches r's anchor renditions on samples of src (whose video
// is vd), one per tune range, and interpolates the others. targets are r's renditions as
// filtered for the source, none taller than MaxHeight. Scratch files
// go in workdir.
//
// From an HDR source, the renditions of encoders that aren't SDR-only
// are HDR, and are tuned for their HDR settings with tune's HDR target
// and models; the rest are SDR.
func (tu *Tuner) Tune(ctx context.Context, r *config.Resolved, src string, vd probe.VideoData, targets plan.Targets, workdir string) ([]Result, error) {
	for _, t := range targets {
		if t.Height > MaxHeight {
			return nil, fmt.Errorf("can't tune %s: taller than %dp", t.Name, MaxHeight)
		}
	}
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return nil, err
	}
	clips, err := tu.cut(ctx, r.Tune.Ranges, src, vd, workdir)
	if err != nil {
		return nil, err
	}
	hdr := vd.Tone() == probe.HDR
	models, err := loadModels(r.Tune)
	if err != nil {
		return nil, err
	}
	sourceID, err := fileid.Content(src)
	if err != nil {
		return nil, err
	}
	past, err := loadResults(tu.Results)
	if err != nil {
		return nil, err
	}

	results := make([]Result, len(targets))
	scorer := func(i int) string {
		t, hdrOut := forTone(targets[i], hdr)
		return models.forTarget(t, hdrOut).ScorerAt(t.Height)
	}
	// Set up every anchor's search first, since that shares the clips'
	// reference lists, then run the searches, several at once.
	type anchor struct {
		enc       string
		i         int
		t         *plan.Target
		hdr       bool
		log       *slog.Logger
		judged    []judging
		toneMap   bool
		prefilter string
		bitrate   float64
		device    string
	}
	var anchors []*anchor
	byEnc := Anchors(targets, r.Tune.Anchors, scorer)
	encs := make([]string, 0, len(byEnc))
	for enc := range byEnc {
		encs = append(encs, enc)
	}
	slices.Sort(encs)
	for _, enc := range encs {
		for _, i := range byEnc[enc] {
			t, hdrOut := forTone(targets[i], hdr)
			// Searches for several videos' renditions can share a log,
			// and a rendition is tuned once per tone, so its logs say
			// which video and which tone.
			log := slog.With("video", r.Name, "rendition", t.Name, "tone", toneName(hdrOut))
			// SDR-only encoders tone-map HDR, as a render would, and are
			// judged against a tone-mapped reference. The rest are judged
			// with both sides tone-mapped, since VMAF is an SDR metric,
			// unless an HDR model judges them as HDR.
			toneMap := t.Encoder.SDROnly && hdr
			model := models.forTarget(t, hdrOut)
			if m := models.sdr.forHeight(t.Height); !hdrOut && m.HDR {
				log.Warn("HDR VMAF model can't judge an SDR rendition; using the built-in model; set tune.hdr.vmaf_model instead",
					"model", m.Name())
			}
			prefilter := ""
			if hdrOut && !model.HDR {
				prefilter = plan.ToneMapSDR
			}
			scorer := bench.ScorerVersion
			if id := model.ID(); id != "" {
				scorer += " " + id
			}
			device := ""
			if tu.DeviceClass != nil {
				if device, err = tu.DeviceClass(t.Encoder.Codec); err != nil {
					return nil, fmt.Errorf("tuning %s: %w", t.Name, err)
				}
			}
			var judged []judging
			for _, c := range clips {
				ref := tu.reference(c.refs, vd, t, toneMap, c.dir)
				ref.model = model
				judged = append(judged, judging{clip: c, ref: ref, key: trialKey{
					source: sourceID, start: c.Start, duration: c.Duration,
					reference: fmt.Sprintf("%dx%d tonemap=%v %s", ref.width, ref.height, toneMap, ref.transfer),
					prefilter: prefilter, ffmpeg: tu.FFmpegVersion, scorer: scorer, device: device,
				}})
			}
			anchors = append(anchors, &anchor{enc: enc, i: i, t: t, hdr: hdrOut, log: log, judged: judged, toneMap: toneMap, prefilter: prefilter, device: device})
		}
	}

	for _, t := range targets {
		detail := "interpolated after the searches"
		if slices.ContainsFunc(anchors, func(a *anchor) bool { return a.t.Name == t.Name }) {
			detail = "search"
		}
		progress.QueueTask(ctx, r.Name, tu.TaskPrefix+TaskName(t, hdr), detail)
	}

	err = runLimited(ctx, tu.Jobs, len(anchors), func(ctx context.Context, n int) error {
		a := anchors[n]
		task := tu.TaskPrefix + TaskName(targets[a.i], hdr)
		progress.StartTask(ctx, r.Name, task, "")
		update := func(detail string) { progress.UpdateTask(ctx, r.Name, task, detail) }
		res, bitrate, err := tu.search(ctx, a.log, target(r, a.t, a.hdr), a.t, a.judged, a.toneMap, a.prefilter, past, update)
		if err != nil {
			progress.FinishTask(ctx, r.Name, task, "", err)
			return fmt.Errorf("tuning %s: %w", a.t.Name, err)
		}
		progress.FinishTask(ctx, r.Name, task, fmt.Sprintf("%s · VMAF %.1f · %s · %d trials (%d cached)",
			qualityText(a.t, res.Quality), res.VMAF, FormatBitrate(res.Bitrate), res.Encodes+res.Cached, res.Cached), nil)
		res.HDR, res.Device = a.hdr, a.device
		results[a.i] = res
		a.bitrate = bitrate
		return nil
	})
	if err != nil {
		return nil, err
	}
	byEncoder := map[string][]Point{}
	device := map[string]string{}
	for _, a := range anchors {
		device[a.enc] = a.device
		byEncoder[a.enc] = append(byEncoder[a.enc], Point{Height: a.t.Height, Quality: results[a.i].Quality, Bitrate: a.bitrate})
	}

	for i, t := range targets {
		if results[i].Rendition != "" {
			continue
		}
		_, hdrOut := forTone(t, hdr)
		spec := qualitySpec(&t.Encoder)
		q, b := Interpolate(byEncoder[t.EncoderName], t.Height, spec.Scale == "log")
		results[i] = Result{
			Rendition:    t.Name,
			Quality:      spec.IndexToQuality(spec.QualityToIndex(q)),
			Bitrate:      roundBitrate(b),
			Target:       target(r, t, hdrOut),
			Model:        models.forTarget(t, hdrOut).Name(),
			Interpolated: true,
			HDR:          hdrOut,
			Device:       device[t.EncoderName],
		}
		progress.FinishTask(ctx, r.Name, tu.TaskPrefix+TaskName(t, hdr), fmt.Sprintf("%s · %s · interpolated",
			qualityText(t, results[i].Quality), FormatBitrate(results[i].Bitrate)), nil)
	}
	return results, nil
}

// clip is the sample cut from one tune range, and the references made
// from it, which live in dir.
type clip struct {
	config.TuneRange
	sample  string
	codec   string // the sample's video codec
	seconds float64
	fps     float64 // the sample's frame rate, for scoring's progress
	dir     string
	refs    map[refKey]reference
}

// cut cuts a sample from src (whose video is vd) for each range.
func (tu *Tuner) cut(ctx context.Context, ranges []config.TuneRange, src string, vd probe.VideoData, workdir string) ([]*clip, error) {
	var clips []*clip
	for i, tr := range ranges {
		start, err := config.ParseOffset(tr.Start)
		if err != nil {
			return nil, fmt.Errorf("tune.ranges[%d]: %w", i, err)
		}
		length, err := config.ParseOffset(tr.Duration)
		if err != nil {
			return nil, fmt.Errorf("tune.ranges[%d]: %w", i, err)
		}
		// Frame timing leaves a range that ends at the source's end a
		// little short.
		if vd.Duration > 0 && start+length > vd.Duration+time.Second/2 {
			return nil, fmt.Errorf("tune.ranges[%d] (%s) runs past the end of %s, which lasts %v", i, tr, src, vd.Duration.Round(time.Millisecond))
		}
		c := &clip{TuneRange: tr, dir: filepath.Join(workdir, fmt.Sprintf("range%d", i)), refs: map[refKey]reference{}}
		if err := os.MkdirAll(c.dir, 0o755); err != nil {
			return nil, err
		}
		c.sample = filepath.Join(c.dir, "sample.mkv")
		if err := tu.ffmpeg(ctx, "-ss", tr.Start, "-i", src, "-t", tr.Duration, "-map", "0:v:0", "-c", "copy", c.sample); err != nil {
			return nil, fmt.Errorf("cutting sample %s: %w", tr, err)
		}
		cvd, err := tu.Prober.Probe(ctx, c.sample)
		if err != nil {
			return nil, err
		}
		if cvd.Duration <= 0 {
			return nil, fmt.Errorf("sample %s of %s is empty: is it past the end?", tr, src)
		}
		c.codec, c.seconds, c.fps = cvd.Codec, cvd.Duration.Seconds(), cvd.FPS
		clips = append(clips, c)
	}
	return clips, nil
}

// judging is how a rendition is judged on one clip: the reference it's
// scored against, and the key its trials are recorded under.
type judging struct {
	*clip
	ref reference
	key trialKey
}

// refKey picks a reference: its size, and whether it is tone-mapped.
type refKey struct {
	width, height uint64
	toneMap       bool
}

// reference is the sample at the size a rendition is judged at.
type reference struct {
	path          string
	width, height uint64
	transfer      string // color transfer, as ffprobe names it
	toneMap       bool   // tone-mapped to SDR from an HDR sample
	// model is what renditions are scored with against it.
	model bench.VMAFModel
}

// toneName is how logs name an SDR or HDR rendition.
func toneName(hdr bool) string {
	if hdr {
		return "hdr"
	}
	return "sdr"
}

// forTone returns t as it is encoded from a source that is HDR or
// not, and whether that encode is HDR.
func forTone(t *plan.Target, hdr bool) (*plan.Target, bool) {
	if hdr && !t.Encoder.SDROnly {
		return t.ForHDR(), true
	}
	return t, false
}

// TaskName is how progress reports name t's tune from a source that is
// HDR or not: its output tone and rendition, like "hdr/av1-1080".
func TaskName(t *plan.Target, hdrSource bool) string {
	_, hdrOut := forTone(t, hdrSource)
	return toneName(hdrOut) + "/" + t.Name
}

// models are the VMAF models tune scores SDR and HDR renditions with.
type models struct{ sdr, hdr modelPair }

// modelPair is base, and uhd for renditions 2160p and up.
type modelPair struct{ base, uhd bench.VMAFModel }

func loadModels(t config.Tune) (models, error) {
	sdr, err := loadPair(t.VMAFModel, t.VMAFModel2160)
	if err != nil {
		return models{}, err
	}
	hdr := sdr
	if t.HDR.VMAFModel != "" {
		if hdr, err = loadPair(t.HDR.VMAFModel, t.HDR.VMAFModel2160); err != nil {
			return models{}, err
		}
	}
	return models{sdr, hdr}, nil
}

func loadPair(base, uhd string) (modelPair, error) {
	load := func(path string) (bench.VMAFModel, error) {
		if path == "" || path == config.BuiltinVMAFModel {
			return bench.VMAFModel{}, nil
		}
		return bench.LoadVMAFModel(path)
	}
	var p modelPair
	var err error
	if p.base, err = load(base); err != nil {
		return modelPair{}, err
	}
	p.uhd = p.base
	if uhd != "" {
		if p.uhd, err = load(uhd); err != nil {
			return modelPair{}, err
		}
	}
	return p, nil
}

func (m modelPair) forHeight(h uint64) bench.VMAFModel {
	if h >= 2160 {
		return m.uhd
	}
	return m.base
}

// forTarget returns the model t is scored with as an SDR or HDR
// rendition. An HDR model can't judge SDR, so SDR renditions fall back
// from one to the built-in model.
func (m models) forTarget(t *plan.Target, hdr bool) bench.VMAFModel {
	if hdr {
		return m.hdr.forHeight(t.Height)
	}
	if model := m.sdr.forHeight(t.Height); !model.HDR {
		return model
	}
	return bench.VMAFModel{}
}

// MaxHeight is the tallest rendition tune can judge: VMAF's largest
// model is trained for 2160p, and its scores say nothing reliable
// about 6K or 8K.
const MaxHeight = 2160

// reference returns the reference that t is judged against, without
// making it; makeReference does that when a trial first needs it.
// Each rendition is judged at its own size, so its score measures
// what the encoder lost rather than what the smaller size can't hold:
// the snow in a 4K clip can't survive a scale to 480p however well
// that's encoded.
func (tu *Tuner) reference(refs map[refKey]reference, vd probe.VideoData, t *plan.Target, toneMap bool, workdir string) reference {
	w, h := t.Width, t.Height
	key := refKey{w, h, toneMap}
	if ref, ok := refs[key]; ok {
		return ref
	}
	name, transfer := fmt.Sprintf("ref-%d.mkv", h), vd.ColorTransfer
	if toneMap {
		name, transfer = fmt.Sprintf("ref-%d-sdr.mkv", h), "bt709" // what ToneMapSDR writes
	}
	ref := reference{
		path:     filepath.Join(workdir, name),
		width:    w,
		height:   h,
		transfer: transfer,
		toneMap:  toneMap,
	}
	refs[key] = ref
	return ref
}

// makeReference writes ref from sample, unless it already exists.
// Searches running at once may share a reference, so it's made once,
// and the others wait for it.
func (tu *Tuner) makeReference(ctx context.Context, sample string, ref reference) error {
	tu.refsMu.Lock()
	b, ok := tu.refs[ref.path]
	if !ok {
		if tu.refs == nil {
			tu.refs = map[string]*refBuild{}
		}
		b = &refBuild{done: make(chan struct{})}
		tu.refs[ref.path] = b
	}
	tu.refsMu.Unlock()
	if ok {
		select {
		case <-b.done:
			return b.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	b.err = tu.writeReference(ctx, sample, ref)
	close(b.done)
	return b.err
}

// writeReference writes ref from sample, unless it already exists. It
// writes to a temporary name first, so an interrupted run never leaves
// a partial reference for a later one to trust.
func (tu *Tuner) writeReference(ctx context.Context, sample string, ref reference) error {
	if _, err := os.Stat(ref.path); err == nil {
		return nil
	}
	// FFV1 is lossless, so the reference adds no error of its own.
	vf := plan.Scale(ref.width, ref.height)
	if ref.toneMap {
		// ToneMapSDR leaves float RGB, which FFV1 stores only at level
		// 4 in ffmpeg 8 and up (older ones converted it silently), so
		// convert to 16-bit RGB, which is lossless enough to score.
		vf = plan.ToneMapSDR + "," + vf + ",format=gbrp16le"
	}
	if tu.Chains != nil {
		_, err := tu.Chains.RunChain(ctx, &ffmpeg.Chain{
			Label:   "tune reference " + filepath.Base(ref.path),
			Cmds:    [][]string{ffmpegArgv("-i", sample, "-vf", vf, "-c:v", "ffv1", "-level", "3", ref.path)},
			Outputs: []string{ref.path},
		})
		if err != nil {
			return fmt.Errorf("making %dp reference: %w", ref.height, err)
		}
		return nil
	}
	partial := strings.TrimSuffix(ref.path, ".mkv") + ".partial.mkv"
	if err := tu.ffmpeg(ctx, "-i", sample, "-vf", vf, "-c:v", "ffv1", "-level", "3", partial); err != nil {
		os.Remove(partial)
		return fmt.Errorf("making %dp reference: %w", ref.height, err)
	}
	return os.Rename(partial, ref.path)
}

// runLimited calls f for 0 through n-1, at most jobs at once (at
// least one). The first error cancels the calls still running and is
// returned once they've all stopped.
func runLimited(ctx context.Context, jobs, n int, f func(ctx context.Context, i int) error) error {
	jobs = max(jobs, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	sem := make(chan struct{}, jobs)
	for i := range n {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := f(ctx, i); err != nil {
				mu.Lock()
				if first == nil {
					first = err
					cancel()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}

// qualitySpec is the search range for an encoder: its quality_scale
// and the codec's defaults (see config.Encoder.Scale), with linear
// steps finer than 0.5 coarsened to 0.5, finer than a few seconds of
// sample can resolve anyway. Log steps are kept, since they're set for
// the purpose.
func qualitySpec(e *config.Encoder) bench.Quality {
	q, ok := bench.EncoderQuality(e)
	if !ok {
		q = bench.Quality{Flag: e.QualityFlag, Min: 0, Max: 63, Step: 1, HigherIsBetter: new(bool)}
	}
	if q.Scale != "log" && q.Step < 0.5 {
		q.Step = 0.5
	}
	return q
}

func target(r *config.Resolved, t *plan.Target, hdr bool) float64 {
	return r.Tune.Target(r.Renditions[t.Name], hdr)
}

// search finds the worst quality setting at which t, encoded from
// each clip without bitrate caps (and tone-mapped first with toneMap),
// reaches goal on all of them. A setting's trial is the combination of
// its clips' (see combine), and the result's bitrate is its. Trials
// recorded in past under each clip's key are used instead of encoding
// again, and new ones are recorded there.
// qualityText shows quality as t's encoder takes it, like "crf 24.5".
func qualityText(t *plan.Target, quality float64) string {
	return strings.TrimPrefix(t.Encoder.QualityFlag, "-") + " " + strconv.FormatFloat(quality, 'f', -1, 64)
}

func (tu *Tuner) search(ctx context.Context, log *slog.Logger, goal float64, t *plan.Target, clips []judging, toneMap bool, prefilter string, past *results, update func(detail string)) (Result, float64, error) {
	spec := qualitySpec(&t.Encoder)
	s := bench.NewSearch(spec.Steps(), spec.QualityToIndex(t.Quality))
	// One step is worth less than a few seconds of sample can measure.
	s.WithinStep = true
	trialJob := func(c judging, q float64) *ffmpeg.Job {
		tr := *t
		tr.Quality = q
		tr.Encoder.CapBitrate = false
		// A trial is judged on its video alone, in an MP4 like a
		// stream's, whatever file a files output puts it in.
		tr.File, tr.Audio = "", nil
		return tr.Job(plan.Source{Label: "tune", Path: c.sample, Codec: c.codec, ID: "sample"}, c.dir, toneMap)
	}
	for i := range clips {
		clips[i].key.args = withoutQuality(trialJob(clips[i], 0).Args, t.Encoder.QualityFlags())
	}
	// lookup returns the trial at q if every clip's is recorded.
	lookup := func(q float64) (trial, []trial, bool) {
		var each []trial
		for _, c := range clips {
			p, ok := past.lookup(c.key, q)
			if !ok {
				return trial{}, nil, false
			}
			each = append(each, p)
		}
		return combine(each), each, true
	}

	// Start from the closest bracket the past trials give, judged
	// against this target: the worst passing setting and the best
	// failing one below it.
	seen := map[int]trial{}
	pass, fail := -1, -1
	for i := 0; i <= spec.Steps(); i++ {
		if p, _, ok := lookup(spec.IndexToQuality(i)); ok {
			seen[i] = p
			if p.vmaf >= goal {
				pass = i
			}
		}
	}
	for i := range seen {
		if seen[i].vmaf < goal && i > pass && (fail < 0 || i < fail) {
			fail = i
		}
	}
	for _, i := range []int{pass, fail} {
		if i >= 0 {
			s.Observe(i, seen[i].vmaf >= goal, seen[i].vmaf-goal)
		}
	}

	encodes := 0
	for {
		i, outcome := s.Next()
		if outcome != bench.Searching {
			best := s.Answer()
			if best < 0 {
				// Nothing passes: the best quality in range is the most
				// that can be done.
				best = 0
				if _, ok := seen[0]; !ok {
					return Result{}, 0, fmt.Errorf("no quality setting reached VMAF %.1f", goal)
				}
			}
			p := seen[best]
			res := Result{
				Rendition: t.Name, Quality: spec.IndexToQuality(best), Bitrate: roundBitrate(p.bitrate),
				VMAF: p.vmaf, Target: goal, Model: clips[0].ref.model.Name(), Outcome: outcome, Encodes: encodes, Cached: len(seen) - encodes,
			}
			log.Info("Tuned", "quality", res.Quality, "vmaf", p.vmaf,
				"bitrate", FormatBitrate(res.Bitrate), "outcome", outcome, "encodes", encodes, "cached", res.Cached)
			return res, p.bitrate, nil
		}

		q := spec.IndexToQuality(i)
		p, cached := seen[i]
		var each []trial
		if !cached {
			for k, c := range clips {
				ct, ok := past.lookup(c.key, q)
				if !ok {
					var err error
					var report func(step string, p bench.Progress)
					if update != nil {
						what := fmt.Sprintf("trial %d: %s", len(seen)+1, qualityText(t, q))
						if len(clips) > 1 {
							what += fmt.Sprintf(" · range %d/%d", k+1, len(clips))
						}
						report = func(step string, p bench.Progress) { update(what + " · " + step + " " + p.String()) }
					}
					if ct, err = tu.trial(ctx, trialJob(c, q), c, prefilter, report); err != nil {
						return Result{}, 0, err
					}
					if err := past.record(c.key, t.Name, q, ct); err != nil {
						return Result{}, 0, fmt.Errorf("recording trial: %w", err)
					}
				}
				each = append(each, ct)
			}
			encodes++
			p = combine(each)
			seen[i] = p
		} else if len(clips) > 1 {
			_, each, _ = lookup(q)
		}
		margin := p.vmaf - goal
		attrs := []any{"quality", q, "vmaf", p.vmaf, "pass", margin >= 0, "cached", cached}
		if len(clips) > 1 && each != nil {
			vmafs := make([]float64, len(each))
			for j, e := range each {
				vmafs[j] = e.vmaf
			}
			attrs = append(attrs, "ranges", vmafs)
		}
		log.Info("Trial", attrs...)
		if update != nil {
			update(fmt.Sprintf("trial %d: %s → VMAF %.1f (target %g)", len(seen), qualityText(t, q), p.vmaf, goal))
		}
		s.Observe(i, margin >= 0, margin)
	}
}

// combine is a setting's trial over several clips: its worst VMAF,
// since it passes only if every clip does, and its highest bitrate, so
// a cap taken from it holds for the hardest clip.
func combine(each []trial) trial {
	c := each[0]
	for _, e := range each[1:] {
		c.vmaf = min(c.vmaf, e.vmaf)
		c.bitrate = max(c.bitrate, e.bitrate)
	}
	return c
}

// trial encodes c's sample with job and scores it against c's
// reference. report, if set, is told how far the encode ("encoding")
// and then the scoring ("scoring") have got, every second or so.
func (tu *Tuner) trial(ctx context.Context, job *ffmpeg.Job, c judging, prefilter string, report func(step string, p bench.Progress)) (trial, error) {
	sample, seconds, ref, workdir := c.sample, c.seconds, c.ref, c.dir
	if err := tu.makeReference(ctx, sample, ref); err != nil {
		return trial{}, err
	}
	out := job.Output
	args := slices.Concat(job.InputArgs, []string{"-i", sample}, job.Args)
	total := time.Duration(seconds * float64(time.Second))
	var encode, score func(bench.Progress)
	if report != nil {
		encode = func(p bench.Progress) { report("encoding", p) }
		score = func(p bench.Progress) { report("scoring", p) }
	}
	if tu.Chains != nil {
		return tu.remoteTrial(ctx, args, out, c, prefilter, total, report)
	}
	if err := tu.ffmpegProgress(ctx, total, encode, append(args, out)...); err != nil {
		return trial{}, err
	}
	st, err := os.Stat(out)
	if err != nil {
		return trial{}, err
	}
	m, err := bench.ScoreProgress(ctx, tu.Exec, out, ref.path, ref.width, ref.height, tu.Threads, workdir, filepath.Base(out), prefilter, ref.transfer, ref.model,
		total, c.fps, score)
	os.Remove(out)
	if err != nil {
		return trial{}, err
	}
	return trial{vmaf: m.VMAF, bitrate: float64(st.Size()) * 8 / seconds}, nil
}

// withoutQuality returns args with the value after the last of each
// of flags (the quality flag and any linked to it) replaced by a
// placeholder, so trials at every quality share a key.
func withoutQuality(args []string, flags []string) []string {
	out := slices.Clone(args)
	for _, flag := range flags {
		for i := len(out) - 2; i >= 0; i-- {
			if out[i] == flag {
				out[i+1] = "{quality}"
				break
			}
		}
	}
	return out
}

// remoteTrial is trial, with the encode and the scoring run together
// by tu.Chains. The encode goes to the chain's scratch directory, so it
// stays on the machine that scores it; the scoring's logs come back.
func (tu *Tuner) remoteTrial(ctx context.Context, args []string, out string, c judging, prefilter string, total time.Duration, report func(step string, p bench.Progress)) (trial, error) {
	name := filepath.Base(out)
	scratch := filepath.Join(c.dir, "scratch-"+strings.TrimSuffix(name, filepath.Ext(name)))
	out = filepath.Join(scratch, name)
	sc, err := bench.PrepareScore(out, c.ref.path, c.ref.width, c.ref.height, tu.Threads, c.dir, name, prefilter, c.ref.transfer, c.ref.model)
	if err != nil {
		return trial{}, err
	}
	defer sc.Close()
	chain := &ffmpeg.Chain{
		Label:   "tune trial " + name,
		Cmds:    [][]string{ffmpegArgv(append(args, out)...), sc.Argv},
		Scratch: scratch,
		Outputs: sc.Outputs,
		Sizes:   []string{out},
		Pin:     c.key.device,
		Total:   total,
	}
	if report != nil {
		chain.Progress = func(step int, p ffmpeg.Progress) {
			if step == 0 {
				report("encoding", p)
			} else {
				report("scoring", ffmpeg.Progress{Elapsed: p.Elapsed})
			}
		}
	}
	sizes, err := tu.Chains.RunChain(ctx, chain)
	if err != nil {
		return trial{}, err
	}
	m, err := sc.Read()
	if err != nil {
		return trial{}, err
	}
	return trial{vmaf: m.VMAF, bitrate: float64(sizes[0]) * 8 / c.seconds}, nil
}

// ffmpegArgv is the ffmpeg command tune runs with args.
func ffmpegArgv(args ...string) []string {
	return slices.Concat([]string{"ffmpeg", "-hide_banner", "-loglevel", "error", "-nostats", "-y"}, args)
}

func (tu *Tuner) ffmpeg(ctx context.Context, args ...string) error {
	return tu.ffmpegProgress(ctx, 0, nil, args...)
}

// ffmpegProgress runs ffmpeg with args, an encode of input lasting
// total, telling progress how far it has got if it's set and Exec can.
func (tu *Tuner) ffmpegProgress(ctx context.Context, total time.Duration, progress func(bench.Progress), args ...string) error {
	argv := ffmpegArgv(args...)
	if enc, ok := tu.Exec.(bench.Encoder); ok && progress != nil {
		_, err := enc.Encode(ctx, argv, total, progress)
		return err
	}
	_, err := tu.Exec.Exec(ctx, argv)
	return err
}
