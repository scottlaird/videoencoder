// Package bench finds, for each candidate set of encoder flags, the
// lowest-quality setting (and so the smallest file) that still reaches
// a target VMAF on each sample clip.
package bench

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"

	"go.yaml.in/yaml/v4"

	"github.com/scottlaird/videoencoder/internal/config"
)

// Config is the contents of bench.yaml. Relative paths are relative to
// the config file.
type Config struct {
	// Path is the file the config was loaded from, and Job the queue
	// work file it runs for, if any; both are logged with each result.
	Path string `yaml:"-"`
	Job  string `yaml:"-"`
	// Samples is a directory of sample clips.
	Samples string `yaml:"samples"`
	// Workdir holds results.csv, best.csv, kept encodes and scratch
	// files. Defaults to "bench".
	Workdir string `yaml:"workdir"`
	// Keep says which encodes outlive their search: "answer" (the
	// default) keeps each pair's best encode in workdir/keep, for
	// comparing by eye; "all" also keeps every other scored encode, in
	// workdir/objects by SHA-256 (see ObjectPath), for scoring later
	// with other metrics. Ladder rungs aren't kept either way.
	Keep string `yaml:"keep"`
	// Scales lists heights to test samples at. Taller samples are
	// downscaled once (cached in workdir/samples); a sample no taller
	// than a scale is used as it is. Empty means native size only.
	Scales []uint64 `yaml:"scales"`
	// References maps a sample's file name to another file in Samples
	// to score it against instead of itself: say, an H.265 export
	// scored against the ProRes master it was made from, to see what
	// encoding from the export costs. The two must have the same
	// frames. Scaled copies are scored against the reference's copies.
	References map[string]string `yaml:"references"`
	// SeedResults is another machine's results.csv, read but never
	// written. A search whose sample and flagset it already answers
	// (same sample name, same args and quality flag, same scoring)
	// starts at that answer and tries its neighbors first, so it
	// usually takes two encodes: for timing the same encodes on new
	// hardware without searching again. Without it, a search starts
	// from this log's answers for other samples.
	SeedResults string `yaml:"seed_results"`
	// SeedVMAFDelta, if above 0, lets a search stop at SeedResults's
	// answer without showing that the next step fails: when the encode
	// there passes, its VMAF is within SeedVMAFDelta of the seed log's
	// encode, and the seed log's own search was finished. Any other
	// result searches as usual. Batched searches (Batch) encode more
	// than the answer in their first round, so this saves them little.
	SeedVMAFDelta float64 `yaml:"seed_vmaf_delta"`
	// An encode passes when its mean VMAF reaches TargetVMAF (default
	// 95) and it meets the optional color limits. VMAF ignores chroma,
	// so a color cast only fails an encode through MinCIEDE2000 (a
	// higher-is-better score; ~50 is a barely visible shift) or
	// MinChromaPSNR (the worse of the Cb and Cr PSNRs, in dB).
	TargetVMAF    float64 `yaml:"target_vmaf"`
	MinCIEDE2000  float64 `yaml:"min_ciede2000"`
	MinChromaPSNR float64 `yaml:"min_chroma_psnr"`
	// MaxColorShift fails encodes whose block color shift at the
	// 99.9th percentile (Metrics.ColorShiftP999) exceeds it: a local
	// color cast that the frame averages above miss. 0 means no
	// limit. On the Pyramid Creek HDR sample, encodes that looked fine
	// measured at most 2.54 and those with a visible cast at least
	// 2.92, so 2.7 is a reasonable starting point.
	MaxColorShift float64 `yaml:"max_color_shift"`
	// OldMaxColorShift is max_color_shift's first spelling, still read.
	OldMaxColorShift float64 `yaml:"max_colour_shift"`
	// MaxColorFlicker fails encodes whose block color flicker at the
	// 99.9th percentile (Metrics.ColorFlickerP999) exceeds it: a color
	// cast that comes and goes. 0 means no limit. On Pyramid Creek,
	// fine encodes measured at most 1.12 and those with a visible
	// flickering cast at least 1.32; 1.25 is a starting point.
	MaxColorFlicker float64 `yaml:"max_color_flicker"`
	// VMAFThreads is passed to libvmaf's n_threads; VMAFJobs is how many
	// scorings run at once.
	VMAFThreads int `yaml:"vmaf_threads"`
	VMAFJobs    int `yaml:"vmaf_jobs"`
	// Batch is how many quality settings each search tries per round
	// (default 1). Above 1, a search's settings for a round are encoded
	// by one ffmpeg, which decodes the sample once for all of them, and
	// scored in parallel, so searches take fewer rounds for more
	// encodes in all. Those encodes' times aren't their own: their rows
	// are logged untimed, and a search that ends on one encodes its
	// answer again by itself, for a time that is. It's the default for
	// flagsets whose encoder BatchByEncoder doesn't name and that don't
	// set Flagset.Batch themselves.
	Batch int `yaml:"batch"`
	// BatchByEncoder sets Batch for flagsets by encoder (as -c:v names
	// it), since what a second encode costs depends on what limits the
	// encoder: almost nothing for hardware with an engine free, about as
	// much as the first for software sharing the same cores.
	BatchByEncoder map[string]int `yaml:"batch_by_encoder"`
	// VMAFModel is a libvmaf JSON model to score SDR samples with,
	// VMAFModel2160 one for samples 2160p and up (default VMAFModel).
	// Unset, or BuiltinVMAFModel, is libvmaf's built-in v0.6.1 model,
	// which switches to its 4K variant at 2160p.
	VMAFModel     string `yaml:"vmaf_model"`
	VMAFModel2160 string `yaml:"vmaf_model_2160"`
	// HDR overrides the target and models for HDR samples.
	HDR      HDRScoring          `yaml:"hdr"`
	Flagsets map[string]*Flagset `yaml:"flagsets"`
	// Ladders encode several of the flagsets from each sample in one
	// ffmpeg, as videoencoder does; see Ladder. Their names share
	// flagsets' namespace, since a queue job lists them as flagsets.
	Ladders map[string]*Ladder `yaml:"ladders"`

	sdrModels, hdrModels modelPair
}

// Ladder is a set of outputs encoded from each sample in one ffmpeg run,
// the way videoencoder makes a video's renditions: the sample is decoded
// once and scaled once per height, and each rung encodes those frames
// at a fixed setting, the answer Answers gives for that flagset on the
// sample's version at that height. So it measures the machine fully
// loaded, as bulk encoding does, rather than one encode at a time.
//
// Each rung is logged as a row of its own (see Row.Ladder), scored
// against the sample's version at its height. The rows share the run's
// times, so they aren't Timed, and a BatchID. Their FlagsetKey is the
// rung's own, not the flagset's, so searches and answers ignore them.
// A rung taller than the sample is left out; a ladder whose answers
// change runs again.
type Ladder struct {
	Rungs []Rung `yaml:"rungs"`
	// Answers is the results log whose answers set the rungs' settings:
	// by default SeedResults, or this config's own log if that's unset.
	// A rung it has no answer for fails the ladder on that sample.
	Answers string `yaml:"answers"`
}

// Rung is one of a Ladder's outputs: a flagset, at a height that must be
// one of the config's Scales.
type Rung struct {
	Flagset string `yaml:"flagset"`
	Height  uint64 `yaml:"height"`
	// QualityFrom, if set, is another of the scales: the rung encodes at
	// its flagset's answer at that height plus QualityOffset, kept within
	// the flagset's quality range, rather than at its own answer. As
	// videoencoder's renditions do for heights VMAF can't judge, such as
	// 4320 from 2160.
	QualityFrom   uint64  `yaml:"quality_from"`
	QualityOffset float64 `yaml:"quality_offset"`
}

// LadderNames returns the ladder names in sorted order.
func (c *Config) LadderNames() []string {
	names := make([]string, 0, len(c.Ladders))
	for n := range c.Ladders {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// HDRScoring is how HDR samples are judged. Unset fields fall back to
// the SDR ones. An HDR model (such as Netflix's hdr_vmaf_v1) scores
// both sides as HDR; any other model scores them tone-mapped to SDR.
type HDRScoring struct {
	TargetVMAF    float64 `yaml:"target_vmaf"`
	VMAFModel     string  `yaml:"vmaf_model"`
	VMAFModel2160 string  `yaml:"vmaf_model_2160"`
}

// BuiltinVMAFModel is the vmaf_model value for libvmaf's own model.
const BuiltinVMAFModel = "v0"

// modelPair is base, and uhd for samples 2160p and up.
type modelPair struct{ base, uhd VMAFModel }

func (m modelPair) forHeight(h uint64) VMAFModel {
	if h >= 2160 {
		return m.uhd
	}
	return m.base
}

func loadModelPair(base, uhd string) (modelPair, error) {
	load := func(path string) (VMAFModel, error) {
		if path == "" || path == BuiltinVMAFModel {
			return VMAFModel{}, nil
		}
		return LoadVMAFModel(path)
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

// Scoring is how one sample's encodes are judged.
type Scoring struct {
	// Scorer is logged with each encode (Row.Scorer): the scoring
	// method's version, and the VMAF model's ID if it isn't built in.
	Scorer string
	Target float64
	Model  VMAFModel
}

// scoring returns how a sample of the given tone and height is judged.
func (c *Config) scoring(hdr bool, height uint64) Scoring {
	s := Scoring{Scorer: scorer, Target: c.TargetVMAF, Model: c.sdrModels.forHeight(height)}
	if hdr {
		s.Model = c.hdrModels.forHeight(height)
		if c.HDR.TargetVMAF != 0 {
			s.Target = c.HDR.TargetVMAF
		}
	}
	if id := s.Model.ID(); id != "" {
		s.Scorer += " " + id
	}
	return s
}

// Scorings maps sample names to how they're judged. Samples it doesn't
// list are judged as SDR with the built-in model.
type Scorings map[string]Scoring

func (sc Scorings) of(c *Config, sample string) Scoring {
	if s, ok := sc[sample]; ok {
		return s
	}
	return Scoring{Scorer: scorer, Target: c.TargetVMAF}
}

// Flagset is one candidate set of encoder options, minus the quality
// setting, which the search supplies.
type Flagset struct {
	Args []string `yaml:"args"`
	// InputArgs go before -i: decoder options, such as
	// "-hwaccel qsv -hwaccel_output_format qsv" to decode the sample on
	// the GPU that encodes it. They're part of the flagset's key, since
	// a hardware decode can hand the encoder different frames.
	InputArgs []string `yaml:"input_args"`
	Quality   Quality  `yaml:"quality"`
	// SDROnly skips HDR samples, for encoders that shouldn't be used
	// for HDR: 8-bit H.264 in PQ, say.
	SDROnly bool `yaml:"sdr_only"`
	// Batch overrides Config.BatchByEncoder and Config.Batch for this
	// flagset; a preset can matter as much as the encoder (NVENC's p4
	// leaves the second engine free; p7 with -tune uhq doesn't). After
	// LoadConfig it holds the setting in effect. It isn't part of the
	// flagset's key: batching changes how encodes are timed, not what
	// they produce.
	Batch int `yaml:"batch"`
}

// Quality describes the flag the search varies. Zero fields are filled
// from the encoder's defaults (see DefaultQuality).
type Quality struct {
	Flag string  `yaml:"flag"`
	Min  float64 `yaml:"min"`
	Max  float64 `yaml:"max"`
	Step float64 `yaml:"step"`
	// Scale is how settings are spaced between Min and Max: "linear"
	// (the default) steps by Step, and "log" multiplies by about e^Step
	// (adjusted so that whole steps span the range), so a Step of 0.05
	// is about 5% per step. Log suits settings that are
	// themselves bitrates, such as -b:v, whose useful precision is a
	// fraction of the value rather than a fixed amount. Log settings are
	// rounded to four significant figures.
	Scale string `yaml:"scale"`
	// Linked flags take their values from the setting: each is the
	// setting times its Factor, rounded to a whole number, so a VBR
	// search can cap -maxrate at twice whatever -b:v it tries.
	Linked []LinkedFlag `yaml:"linked"`
	// Seed is where the first search starts when no earlier results
	// suggest a better place.
	Seed float64 `yaml:"seed"`
	// HigherIsBetter is true for encoders where a larger number means
	// better quality, such as VideoToolbox's -q:v.
	HigherIsBetter *bool `yaml:"higher_is_better"`
}

// LinkedFlag is a flag whose value follows the quality setting (see
// Quality.Linked).
type LinkedFlag = config.LinkedFlag

// argv is the setting v's flags: the quality flag, then any linked ones.
func (q Quality) argv(v float64) []string {
	a := []string{q.Flag, ftoa(v)}
	for _, l := range q.Linked {
		a = append(a, l.Flag, ftoa(math.Round(v*l.Factor)))
	}
	return a
}

func ptr[T any](v T) *T { return &v }

// DefaultQuality returns the quality flag, range, step, typical value
// and direction for an ffmpeg encoder such as "libx265".
func DefaultQuality(codec string) (Quality, bool) {
	s, ok := config.DefaultQualityScale(codec)
	if !ok {
		return Quality{}, false
	}
	return Quality{Flag: s.Flag, Min: s.Min, Max: s.Max, Step: s.Step, Seed: s.Default, HigherIsBetter: ptr(s.HigherIsBetter)}, true
}

// EncoderQuality returns the quality setting of a videoencoder encoder
// as a search sees it (see config.Encoder.Scale), if its range is known.
func EncoderQuality(e *config.Encoder) (Quality, bool) {
	s, linked, ok := e.Scale()
	if !ok {
		return Quality{}, false
	}
	q := Quality{Flag: s.Flag, Min: s.Min, Max: s.Max, Step: s.Step, Seed: s.Default, HigherIsBetter: ptr(s.HigherIsBetter), Linked: linked}
	if s.Log {
		q.Scale = "log"
	}
	return q, true
}

// Encoder returns the ffmpeg video encoder named in the flagset's
// arguments, or "".
func (f *Flagset) Encoder() string {
	for i := 0; i+1 < len(f.Args); i++ {
		switch f.Args[i] {
		case "-c:v", "-codec:v", "-vcodec":
			return f.Args[i+1]
		}
	}
	return ""
}

func (q *Quality) fillFrom(d Quality) {
	if q.Flag == "" {
		q.Flag = d.Flag
	}
	if q.Min == 0 && q.Max == 0 {
		q.Min, q.Max = d.Min, d.Max
	}
	if q.Step == 0 {
		q.Step = d.Step
	}
	if q.Seed == 0 {
		q.Seed = d.Seed
	}
	if q.HigherIsBetter == nil {
		q.HigherIsBetter = d.HigherIsBetter
	}
}

// LoadConfig reads and validates a bench config, filling in defaults.
// Unknown keys are errors.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	var c Config
	if err := yaml.Load(data, &c, yaml.WithKnownFields()); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if err := c.finish(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Path = path
	return &c, nil
}

func (c *Config) finish(base string) error {
	if c.Samples == "" {
		return fmt.Errorf("samples: required")
	}
	c.Samples = resolve(base, c.Samples)
	if c.Workdir == "" {
		c.Workdir = "bench"
	}
	c.Workdir = resolve(base, c.Workdir)
	if c.SeedResults != "" {
		c.SeedResults = resolve(base, c.SeedResults)
	}
	if c.SeedVMAFDelta < 0 {
		return fmt.Errorf("seed_vmaf_delta: must not be negative")
	}
	if c.SeedVMAFDelta > 0 && c.SeedResults == "" {
		return fmt.Errorf("seed_vmaf_delta: needs seed_results")
	}
	switch c.Keep {
	case "":
		c.Keep = KeepAnswer
	case KeepAnswer, KeepAll:
	default:
		return fmt.Errorf("keep: %q is not %q or %q", c.Keep, KeepAnswer, KeepAll)
	}
	if c.TargetVMAF == 0 {
		c.TargetVMAF = 95
	}
	if c.MaxColorShift == 0 {
		c.MaxColorShift = c.OldMaxColorShift
	}
	if c.VMAFThreads == 0 {
		c.VMAFThreads = 4
	}
	if c.VMAFJobs == 0 {
		c.VMAFJobs = 4
	}
	if c.Batch == 0 {
		c.Batch = 1
	}
	if !validBatch(c.Batch) {
		return fmt.Errorf("batch: must be between 1 and 16")
	}
	for enc, n := range c.BatchByEncoder {
		if !validBatch(n) {
			return fmt.Errorf("batch_by_encoder: %s: must be between 1 and 16", enc)
		}
		// A misspelled encoder would otherwise quietly batch at the
		// default.
		if !slices.ContainsFunc(c.FlagsetNames(), func(name string) bool {
			f := c.Flagsets[name]
			return f != nil && f.Encoder() == enc
		}) {
			return fmt.Errorf("batch_by_encoder: no flagset uses encoder %q", enc)
		}
	}
	if len(c.Flagsets) == 0 {
		return fmt.Errorf("flagsets: at least one required")
	}
	if c.HDR.TargetVMAF < 0 || c.HDR.TargetVMAF > 100 {
		return fmt.Errorf("hdr.target_vmaf: must be between 0 and 100")
	}
	if c.VMAFModel2160 != "" && c.VMAFModel == "" {
		return fmt.Errorf("vmaf_model_2160: needs vmaf_model (%s for the built-in model)", BuiltinVMAFModel)
	}
	if c.HDR.VMAFModel2160 != "" && c.HDR.VMAFModel == "" {
		return fmt.Errorf("hdr.vmaf_model_2160: needs hdr.vmaf_model (%s for the built-in model)", BuiltinVMAFModel)
	}
	for _, p := range []*string{&c.VMAFModel, &c.VMAFModel2160, &c.HDR.VMAFModel, &c.HDR.VMAFModel2160} {
		if *p != "" && *p != BuiltinVMAFModel {
			*p = resolve(base, *p)
		}
	}
	var err error
	if c.sdrModels, err = loadModelPair(c.VMAFModel, c.VMAFModel2160); err != nil {
		return err
	}
	for _, m := range []VMAFModel{c.sdrModels.base, c.sdrModels.uhd} {
		if m.HDR {
			return fmt.Errorf("vmaf_model: HDR model %s can't judge SDR samples; set hdr.vmaf_model instead", m.Name())
		}
	}
	c.hdrModels = c.sdrModels
	if c.HDR.VMAFModel != "" {
		if c.hdrModels, err = loadModelPair(c.HDR.VMAFModel, c.HDR.VMAFModel2160); err != nil {
			return err
		}
	}

	for _, name := range c.FlagsetNames() {
		f := c.Flagsets[name]
		if f == nil || len(f.Args) == 0 {
			return fmt.Errorf("flagset %q: args required", name)
		}
		if d, ok := DefaultQuality(f.Encoder()); ok {
			f.Quality.fillFrom(d)
		}
		switch n, ok := c.BatchByEncoder[f.Encoder()]; {
		case f.Batch != 0:
			if !validBatch(f.Batch) {
				return fmt.Errorf("flagset %q: batch must be between 1 and 16", name)
			}
		case ok:
			f.Batch = n
		default:
			f.Batch = c.Batch
		}
		q := f.Quality
		switch {
		case q.Flag == "":
			return fmt.Errorf("flagset %q: encoder %q has no default quality flag; set quality.flag", name, f.Encoder())
		case q.Step <= 0:
			return fmt.Errorf("flagset %q: quality.step must be positive", name)
		case q.Max <= q.Min:
			return fmt.Errorf("flagset %q: quality.max must exceed quality.min", name)
		case q.Scale != "" && q.Scale != "linear" && q.Scale != "log":
			return fmt.Errorf("flagset %q: quality.scale must be linear or log", name)
		case q.Scale == "log" && q.Min <= 0:
			return fmt.Errorf("flagset %q: a log quality.scale needs a positive quality.min", name)
		case q.Scale == "log" && q.Step < minLogStep:
			// Four significant figures keep steps of 0.2% distinct.
			return fmt.Errorf("flagset %q: a log quality.step must be at least %g", name, minLogStep)
		case q.HigherIsBetter == nil:
			f.Quality.HigherIsBetter = ptr(false)
		}
		if slices.Contains(f.Args, q.Flag) {
			return fmt.Errorf("flagset %q: args must not contain the quality flag %s", name, q.Flag)
		}
		seen := map[string]bool{q.Flag: true}
		for _, l := range q.Linked {
			switch {
			case l.Flag == "":
				return fmt.Errorf("flagset %q: quality.linked needs a flag", name)
			case l.Factor <= 0:
				return fmt.Errorf("flagset %q: quality.linked %s needs a positive factor", name, l.Flag)
			case seen[l.Flag]:
				return fmt.Errorf("flagset %q: quality.linked %s repeats a quality flag", name, l.Flag)
			case slices.Contains(f.Args, l.Flag):
				return fmt.Errorf("flagset %q: args must not contain the linked flag %s", name, l.Flag)
			}
			seen[l.Flag] = true
		}
	}
	for _, name := range c.LadderNames() {
		if err := c.finishLadder(base, name); err != nil {
			return fmt.Errorf("ladder %q: %w", name, err)
		}
	}
	return nil
}

func (c *Config) finishLadder(base, name string) error {
	l := c.Ladders[name]
	if l == nil || len(l.Rungs) == 0 {
		return fmt.Errorf("rungs required")
	}
	if _, ok := c.Flagsets[name]; ok {
		return fmt.Errorf("a flagset has the same name")
	}
	if l.Answers != "" {
		l.Answers = resolve(base, l.Answers)
	}
	type output struct {
		flagset string
		height  uint64
	}
	seen := map[output]bool{}
	for i, r := range l.Rungs {
		fs, ok := c.Flagsets[r.Flagset]
		switch {
		case !ok:
			return fmt.Errorf("rung %d: no flagset %q", i+1, r.Flagset)
		case !slices.Contains(c.Scales, r.Height):
			// Its encodes are scored against the sample's version at
			// that height, which only scales make.
			return fmt.Errorf("rung %d: height %d isn't one of scales", i+1, r.Height)
		case r.QualityFrom != 0 && !slices.Contains(c.Scales, r.QualityFrom):
			return fmt.Errorf("rung %d: quality_from %d isn't one of scales", i+1, r.QualityFrom)
		case r.QualityFrom == 0 && r.QualityOffset != 0:
			return fmt.Errorf("rung %d: quality_offset needs quality_from", i+1)
		case r.QualityOffset != 0 && fs.Quality.Scale == "log":
			// An offset in a bitrate's own units means something
			// different at every height.
			return fmt.Errorf("rung %d: quality_offset needs a linear quality scale", i+1)
		case seen[output{r.Flagset, r.Height}]:
			return fmt.Errorf("rung %d: %s at %d is already a rung", i+1, r.Flagset, r.Height)
		case !slices.Equal(fs.InputArgs, c.Flagsets[l.Rungs[0].Flagset].InputArgs):
			// They share one decode.
			return fmt.Errorf("rung %d: %s's input_args differ from the first rung's", i+1, r.Flagset)
		}
		seen[output{r.Flagset, r.Height}] = true
	}
	return nil
}

func resolve(base, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(base, p)
}

// FlagsetNames returns the flagset names in sorted order.
func (c *Config) FlagsetNames() []string {
	names := make([]string, 0, len(c.Flagsets))
	for n := range c.Flagsets {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Steps is the number of steps between Min and Max.
func (q Quality) Steps() int { return q.steps() }

// IndexToQuality and QualityToIndex convert between step indexes (0 is
// the best quality) and the encoder's values; see Search.
func (q Quality) IndexToQuality(i int) float64 { return q.indexToQuality(i) }
func (q Quality) QualityToIndex(v float64) int { return q.qualityToIndex(v) }

// steps is the number of steps between Min and Max.
func (q Quality) steps() int {
	if q.Scale == "log" {
		return max(1, int(math.Round(math.Log(q.Max/q.Min)/q.Step)))
	}
	return int(math.Round((q.Max - q.Min) / q.Step))
}

// margin is how far m clears the pass criteria, with target as the
// VMAF target: >= 0 passes, and the value is the smallest of the
// per-criterion margins.
func (c *Config) margin(m Metrics, target float64) float64 {
	margin := m.VMAF - target
	if c.MinCIEDE2000 > 0 {
		margin = min(margin, m.CIEDE2000-c.MinCIEDE2000)
	}
	if c.MinChromaPSNR > 0 {
		margin = min(margin, min(m.PSNRCb, m.PSNRCr)-c.MinChromaPSNR)
	}
	if c.MaxColorShift > 0 {
		if math.IsNaN(m.ColorShiftP999) {
			return math.Inf(-1)
		}
		margin = min(margin, c.MaxColorShift-m.ColorShiftP999)
	}
	if c.MaxColorFlicker > 0 {
		if math.IsNaN(m.ColorFlickerP999) {
			return math.Inf(-1)
		}
		margin = min(margin, c.MaxColorFlicker-m.ColorFlickerP999)
	}
	return margin
}

func validBatch(n int) bool { return n >= 1 && n <= 16 }
