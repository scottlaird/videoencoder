// Package config loads videoencoder's layered YAML configuration.
//
// A video's settings are merged from, lowest priority first: the
// built-in defaults (default.yaml), the user's global config, every
// videoencoder.yaml from the filesystem root down to the video's
// directory, the video's entry under "videos:" in those files, its
// "<name>.video.yaml" sidecar, and finally command-line overrides.
//
// Every layer has the same schema. Maps merge key by key, scalars and
// lists replace, and an explicit null deletes an inherited key; that is
// why renditions and encoders are maps keyed by name, so one layer can
// adjust or drop a single rendition.
package config

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed default.yaml
var defaultYAML []byte

// Config is one video's fully merged settings.
type Config struct {
	// Sources maps a label to a source file. Sources are encoded in
	// label order, and the first supplies the audio and poster, so
	// "hdr" before "sdr" works as expected.
	Sources   map[string]string `yaml:"sources"`
	Outdir    string            `yaml:"outdir"`
	Streamdir string            `yaml:"streamdir"`
	// Output is the form the video takes: OutputStream, a ladder
	// packaged into DASH and HLS, or OutputFiles, one file per
	// rendition, named by its File, in Streamdir.
	Output string `yaml:"output"`
	// CopySources adds each source file, under its own name, to the
	// stream, so it's published alongside the renditions.
	CopySources bool `yaml:"copy_sources"`
	// Metadata describes the video, and Library puts that and artwork
	// beside a files output's files.
	Metadata Metadata `yaml:"metadata"`
	Library  Library  `yaml:"library"`
	// SegmentDuration is the length of the stream's segments, in
	// ParseOffset's forms. Every rendition gets a keyframe at each
	// segment boundary, so segments line up across renditions.
	SegmentDuration string                `yaml:"segment_duration"`
	Thumbnails      Thumbnails            `yaml:"thumbnails"`
	Poster          Poster                `yaml:"poster"`
	Publish         Publish               `yaml:"publish"`
	Tune            Tune                  `yaml:"tune"`
	Encoders        map[string]*Encoder   `yaml:"encoders"`
	Renditions      map[string]*Rendition `yaml:"renditions"`
	// Presets are encoder settings that encoders can name. They're
	// folded into the encoders that use them when a config is loaded.
	Presets map[string]*Encoder `yaml:"presets"`
	// Profiles are overlays that pipeline stages encode with.
	Profiles map[string]*Profile `yaml:"profiles"`
	// Pipelines are the stages that build the stream; see Pipeline.
	Pipelines map[string]*Pipeline `yaml:"pipelines"`
}

// layer is the schema of a config file: a Config that may also define
// per-video layers. The video entries are checked when they're used.
type layer struct {
	Config `yaml:",inline"`
	Videos map[string]any `yaml:"videos"`
	// SourceDir, in a project file, is a directory whose video files
	// are each a video of the project file's directory; see
	// scanSources.
	SourceDir string `yaml:"source_dir"`
	// SourceSuffixes, beside a SourceDir, are the endings, without their
	// dashes, that mark a file as a version of another. Unset means
	// DefaultSourceSuffixes.
	SourceSuffixes []string `yaml:"source_suffixes"`
	// Paths is read only from the global config, by LoadPaths, and
	// Commands by LoadCommands.
	Paths    Paths    `yaml:"paths"`
	Commands Commands `yaml:"commands"`
}

// Tune says how "videoencoder tune" picks rendition qualities.
type Tune struct {
	TargetVMAF float64 `yaml:"target_vmaf"`
	// Ranges are the parts of each source that are encoded. A quality
	// setting passes only if it reaches the target on every range.
	Ranges []TuneRange `yaml:"ranges"`
	// Start and Duration were one range's spelling before Ranges; they
	// are read only to say so.
	Start    string `yaml:"start"`
	Duration string `yaml:"duration"`
	Anchors  int    `yaml:"anchors"`
	// Jobs is how many anchor searches run at once; 0 picks one per
	// eight CPU threads.
	Jobs int `yaml:"jobs"`
	// VMAFModel is "v0" (or "") for libvmaf's built-in v0.6.1 models,
	// or the path of a libvmaf JSON model file. VMAFModel2160, if set,
	// replaces it for renditions 2160p and up; the built-in model
	// switches to its 4K variant there by itself.
	VMAFModel     string `yaml:"vmaf_model"`
	VMAFModel2160 string `yaml:"vmaf_model_2160"`
	// HDR replaces these for HDR renditions, which are tuned apart
	// from SDR ones on the HDR source.
	HDR TuneHDR `yaml:"hdr"`
}

// TuneRange is Duration of a source from Start, both in ParseOffset's
// forms.
type TuneRange struct {
	Start    string `yaml:"start"`
	Duration string `yaml:"duration"`
}

// String describes r for people: "8s from 0s".
func (r TuneRange) String() string { return r.Duration + " from " + r.Start }

// TuneHDR is how HDR renditions are tuned. Unset fields follow the
// SDR settings in Tune: target_vmaf, and both models unless
// vmaf_model is set.
type TuneHDR struct {
	TargetVMAF    float64 `yaml:"target_vmaf"`
	VMAFModel     string  `yaml:"vmaf_model"`
	VMAFModel2160 string  `yaml:"vmaf_model_2160"`
}

// BuiltinVMAFModel is the vmaf_model value for libvmaf's own model.
const BuiltinVMAFModel = "v0"

// Thumbnails says how to make seek thumbnails.
type Thumbnails struct {
	Enabled  bool    `yaml:"enabled"`
	Interval float64 `yaml:"interval"` // seconds between thumbnails
	Height   uint64  `yaml:"height"`
	Columns  uint64  `yaml:"columns"`
	Rows     uint64  `yaml:"rows"`
}

// Publish says where finished streams go.
type Publish struct {
	// To names the targets published to after each render.
	To      []string                  `yaml:"to"`
	Targets map[string]*PublishTarget `yaml:"targets"`
}

// PublishTarget is where a render's stream or files go; exactly one
// of its fields is set. Dir copies them to a directory, Link hard-links
// them to one (copying where it can't, as across filesystems), S3
// uploads them to a bucket, and Command runs one of the host's
// delivery commands.
type PublishTarget struct {
	Dir     string         `yaml:"dir"`
	Link    string         `yaml:"link"`
	S3      *S3Target      `yaml:"s3"`
	Command *CommandTarget `yaml:"command"`
	// PerVideo is set when the dir or prefix contains {name}, so the
	// location holds only this video and pruning it is safe.
	PerVideo bool `yaml:"-"`
}

// S3Target is an S3-compatible bucket.
type S3Target struct {
	Endpoint string `yaml:"endpoint"`
	Bucket   string `yaml:"bucket"`
	Prefix   string `yaml:"prefix"`
	Region   string `yaml:"region"`
	Profile  string `yaml:"profile"`
}

// Poster says how to make the video's still images.
type Poster struct {
	Offset         string   `yaml:"offset"`
	Widths         []uint64 `yaml:"widths"`
	Formats        []string `yaml:"formats"`
	GainMapFormats []string `yaml:"gainmap_formats"`
	// HDR adds plain PQ AVIF posters for HDR sources.
	HDR bool `yaml:"hdr"`
}

// PosterFormats are the image formats posters can be written in, and
// GainMapFormats those that can carry a gain map.
var (
	PosterFormats  = []string{"avif", "jpg", "webp"}
	GainMapFormats = []string{"avif", "jpg"}
)

// Encoder is an ffmpeg video encoder and its fixed options. Under
// encoders, it's one slot of the ladder, which renditions name; under
// presets, a reusable set of these fields that a slot can start from.
type Encoder struct {
	// Preset names an entry of presets whose fields this encoder
	// starts from; its own fields replace the preset's.
	Preset string `yaml:"preset"`
	Codec  string `yaml:"codec"`
	// QualityFlag defaults to the codec's usual one (see
	// DefaultQualityScale).
	QualityFlag string `yaml:"quality_flag"`
	// Quality is the quality setting of renditions that don't set
	// their own, defaulting to the codec's typical value.
	Quality *float64 `yaml:"quality"`
	Args    []string `yaml:"args"`
	// GOPArgs set the encoder's longest keyframe interval, with
	// "{gop}" replaced by the frames in one segment. They follow Args.
	GOPArgs []string `yaml:"gop_args"`
	// AudioArgs encode the audio of a file in a files output, such as
	// [-c:a, pcm_s16le]; unset means DefaultAudioArgs. A stream's audio
	// is encoded once, apart from its renditions, so it ignores them.
	AudioArgs []string `yaml:"audio_args"`
	// ExtraArgs follow Args and GOPArgs, so a layer can add an option
	// without repeating the preset's whole list.
	ExtraArgs []string `yaml:"extra_args"`
	// CapBitrate passes each rendition's bitrate as -b:v, with
	// -maxrate and -bufsize at 1.5x. Without it the bitrate is only a
	// label.
	CapBitrate bool `yaml:"cap_bitrate"`
	// SDROnly means the encoder only makes SDR renditions: from SDR
	// sources, and from an HDR source (tone-mapped) only if the video
	// has no SDR source and ToneMaps.
	SDROnly bool `yaml:"sdr_only"`
	// ToneMap is whether an SDR-only encoder makes a video that has no
	// SDR source from its HDR one; see ToneMaps.
	ToneMap *bool `yaml:"tone_map"`
	// QualityScale replaces the codec's default range for the quality
	// setting (see DefaultQualityScale), and is needed for a setting
	// videoencoder has no default for, such as -b:v for VBR.
	QualityScale *EncoderQuality `yaml:"quality_scale"`
	// HWDecode, if set, decodes and scales on the GPU for sources a GPU
	// can decode; the rest, and tone-mapped encodes, use the CPU as if
	// it weren't set.
	HWDecode *HWDecode `yaml:"hwdecode"`
}

// ToneMaps reports whether e, if it's SDR-only, tone-maps a video that
// has no SDR source, rather than making nothing from it. It does unless
// ToneMap is false.
func (e *Encoder) ToneMaps() bool { return e.ToneMap == nil || *e.ToneMap }

// HWDecode is how an encoder has ffmpeg decode and scale on the GPU, so
// frames never pass through main memory.
type HWDecode struct {
	// InputArgs go before the input, such as [-hwaccel, qsv,
	// -hwaccel_output_format, qsv].
	InputArgs []string `yaml:"input_args"`
	// Filter replaces the software scaler, with {width} and {height}
	// filled in. It also sets the pixel format, such as
	// "vpp_qsv=w={width}:h={height}:format=p010": a -pix_fmt among the
	// encoder's arguments is left out, since it would copy the frames
	// back to main memory.
	Filter string `yaml:"filter"`
	// Codecs are the source codecs decoded on the GPU, by ffmpeg's
	// names; unset means DefaultHWDecodeCodecs.
	Codecs []string `yaml:"codecs"`
}

// DefaultHWDecodeCodecs are the codecs GPUs commonly decode. Mastering
// codecs such as ProRes and DNxHR aren't among them: ffmpeg falls back
// to the CPU for those, which is slower than not trying, and with
// DNxHR and Quick Sync produces an empty file.
var DefaultHWDecodeCodecs = []string{"av1", "h264", "hevc", "vp9"}

// Decodes reports whether h, which may be nil, applies to a source in
// codec.
func (h *HWDecode) Decodes(codec string) bool {
	if h == nil {
		return false
	}
	codecs := h.Codecs
	if codecs == nil {
		codecs = DefaultHWDecodeCodecs
	}
	return slices.Contains(codecs, codec)
}

func (h *HWDecode) validate() error {
	if h == nil {
		return nil
	}
	if len(h.InputArgs) == 0 {
		return fmt.Errorf("input_args is required")
	}
	if !strings.Contains(h.Filter, "{width}") || !strings.Contains(h.Filter, "{height}") {
		return fmt.Errorf("filter %q must scale to {width} and {height}", h.Filter)
	}
	return nil
}

// EncoderQuality is the range of an encoder's quality setting, which
// tune searches, and the flags whose values follow it. Zero fields take
// the codec's defaults when quality_flag is the codec's usual one.
type EncoderQuality struct {
	Min  float64 `yaml:"min"`
	Max  float64 `yaml:"max"`
	Step float64 `yaml:"step"`
	// Scale is how settings are spaced: "linear" (the default) steps by
	// Step, and "log" multiplies by about e^Step, which suits settings
	// that are bitrates, such as -b:v, where 0.05 is about 5% a step.
	Scale string `yaml:"scale"`
	// HigherIsBetter is true where a larger number is better quality,
	// as it is for a bitrate.
	HigherIsBetter *bool `yaml:"higher_is_better"`
	// Linked flags are passed after the quality flag with the setting
	// times their factor, rounded to a whole number, so VBR can cap
	// -maxrate and -bufsize at a multiple of whatever -b:v it's given.
	Linked []LinkedFlag `yaml:"linked"`
}

// LinkedFlag is a flag whose value follows the quality setting (see
// EncoderQuality.Linked).
type LinkedFlag struct {
	Flag   string  `yaml:"flag"`
	Factor float64 `yaml:"factor"`
}

// Scale returns e's quality scale and linked flags: quality_scale's
// fields where set, and the codec's defaults for the rest if e uses the
// codec's usual flag. ok is false if the range is still unknown.
func (e *Encoder) Scale() (s QualityScale, linked []LinkedFlag, ok bool) {
	s, known := DefaultQualityScale(e.Codec)
	if !known || s.Flag != e.QualityFlag {
		s = QualityScale{Flag: e.QualityFlag}
	}
	q := e.QualityScale
	if q == nil {
		return s, nil, s.Max > s.Min
	}
	if q.Min != 0 || q.Max != 0 {
		s.Min, s.Max = q.Min, q.Max
	}
	if q.Step != 0 {
		s.Step = q.Step
	}
	if q.Scale != "" {
		s.Log = q.Scale == "log"
	}
	if q.HigherIsBetter != nil {
		s.HigherIsBetter = *q.HigherIsBetter
	}
	return s, q.Linked, s.Max > s.Min && s.Step > 0
}

// Rendition is one output of the ladder.
type Rendition struct {
	Encoder string  `yaml:"encoder"`
	Height  uint64  `yaml:"height"`
	Quality float64 `yaml:"quality"`
	// Bitrate is in bits per second, with an optional k or M suffix.
	Bitrate string `yaml:"bitrate"`
	// Args are extra options for this rendition only.
	Args []string `yaml:"args"`
	// TargetVMAF overrides tune.target_vmaf for this rendition.
	TargetVMAF float64 `yaml:"target_vmaf"`
	// Tune false leaves the rendition out of "videoencoder tune": it
	// isn't searched or interpolated, and its quality and bitrate stay
	// as configured. For fixed rungs, like a bitrate-capped one for
	// slow networks.
	Tune *bool `yaml:"tune"`
	// TunedFor is the codec "videoencoder tune" chose Quality for.
	// Quality settings mean different things to different codecs, so
	// a rendition tuned for one is refused by an encoder using another.
	// For a hardware encoder tuned on a cluster, the class of device it
	// was tuned on follows, as in "hevc_qsv qsv/A310": renders using
	// the quality run only on that class.
	TunedFor string `yaml:"tuned_for"`
	// QualityFrom names a rendition of the same encoder whose quality,
	// plus QualityOffset, replaces Quality. It's resolved after every
	// layer is merged, so it follows that rendition's tuned value, and
	// "" turns it off again. Tune leaves such renditions alone.
	QualityFrom   string  `yaml:"quality_from"`
	QualityOffset float64 `yaml:"quality_offset"`
	// HDR replaces settings for the rendition's HDR encodes: those of
	// an HDR source by an encoder that isn't SDR-only. HDR needs fewer
	// bits than SDR at the same quality setting, so it's tuned apart.
	HDR *RenditionHDR `yaml:"hdr"`
	// Keep is "one" (the default) or "all". When stages of a pipeline
	// both build a rendition's slot, the stream keeps one encode, the
	// preferred stage's; with all, it keeps this rendition's encode
	// beside the others, for experiments.
	Keep string `yaml:"keep"`
	// File is the name of the rendition's file in a files output,
	// relative to streamdir. Its extension picks the container, and
	// {name}, {name_year} (the name and, if it's known, the year, as
	// "hike (2026)"), {rendition}, {source}, {tone} (SDR or HDR),
	// {height} and {resolution} (as 1080p, 4K or 8K) are filled in; unset means DefaultFile.
	File string `yaml:"file"`
}

// Output values.
const (
	OutputStream = "stream"
	OutputFiles  = "files"
)

// DefaultFile is a rendition's File in a files output when it has none.
const DefaultFile = "{name}.{rendition}.mp4"

// DefaultAudioArgs encode a files output's audio when its encoder has
// no audio_args.
var DefaultAudioArgs = []string{"-c:a", "aac", "-b:a", "192k"}

// fileFields are the placeholders a rendition's File may use.
var fileFields = regexp.MustCompile(`\{[^}]*\}`)

func validateFile(f string) error {
	if f == "" {
		return nil
	}
	for _, m := range fileFields.FindAllString(f, -1) {
		if !slices.Contains([]string{"{name}", "{name_year}", "{rendition}", "{source}", "{tone}", "{height}", "{resolution}"}, m) {
			return fmt.Errorf("file %q: unknown field %s (want {name}, {name_year}, {rendition}, {source}, {tone}, {height} or {resolution})", f, m)
		}
	}
	clean := filepath.ToSlash(filepath.Clean(f))
	if filepath.IsAbs(f) || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("file %q: must be a relative path under streamdir", f)
	}
	if filepath.Ext(f) == "" {
		return fmt.Errorf("file %q: needs an extension, which picks the container", f)
	}
	return nil
}

// RenditionHDR holds a rendition's HDR settings. Unset fields follow
// the rendition's SDR ones.
type RenditionHDR struct {
	Quality    *float64 `yaml:"quality"`
	Bitrate    string   `yaml:"bitrate"`
	TargetVMAF float64  `yaml:"target_vmaf"`
}

// HDRQuality is the quality setting of r's HDR encodes.
func (r *Rendition) HDRQuality() float64 {
	if r.HDR != nil && r.HDR.Quality != nil {
		return *r.HDR.Quality
	}
	return r.Quality
}

// HDRBitrate is the bitrate of r's HDR encodes.
func (r *Rendition) HDRBitrate() string {
	if r.HDR != nil && r.HDR.Bitrate != "" {
		return r.HDR.Bitrate
	}
	return r.Bitrate
}

// Target returns the VMAF that tune aims r's SDR or HDR encodes at
// under t, the most specific of: r's own HDR target, tune's HDR
// target, r's target, and tune's. r may be nil.
func (t Tune) Target(r *Rendition, hdr bool) float64 {
	if hdr {
		if r != nil && r.HDR != nil && r.HDR.TargetVMAF > 0 {
			return r.HDR.TargetVMAF
		}
		if t.HDR.TargetVMAF > 0 {
			return t.HDR.TargetVMAF
		}
	}
	if r != nil && r.TargetVMAF > 0 {
		return r.TargetVMAF
	}
	return t.TargetVMAF
}

// Tuned reports whether "videoencoder tune" sets r's quality: unless
// it says tune: false or takes its quality from another rendition. A
// rendition with no config of its own is tuned.
// TunedCodec is the codec part of r's tuned_for.
func (r *Rendition) TunedCodec() string {
	codec, _, _ := strings.Cut(r.TunedFor, " ")
	return codec
}

// TunedDevice is the device class part of r's tuned_for, or "".
func (r *Rendition) TunedDevice() string {
	_, class, _ := strings.Cut(r.TunedFor, " ")
	return strings.TrimSpace(class)
}

func (r *Rendition) Tuned() bool {
	return r == nil || (r.QualityFrom == "" && (r.Tune == nil || *r.Tune))
}

// Follows describes where r's quality comes from, like "av1-2160 + 2",
// or is "" if r sets its own.
func (r *Rendition) Follows() string {
	switch {
	case r == nil || r.QualityFrom == "":
		return ""
	case r.QualityOffset < 0:
		return fmt.Sprintf("%s - %g", r.QualityFrom, -r.QualityOffset)
	default:
		return fmt.Sprintf("%s + %g", r.QualityFrom, r.QualityOffset)
	}
}

// SourceLabels returns the source labels in encoding order.
func (c *Config) SourceLabels() []string {
	labels := make([]string, 0, len(c.Sources))
	for l := range c.Sources {
		labels = append(labels, l)
	}
	slices.Sort(labels)
	return labels
}

// TuneJobs is how many anchor searches tune runs at once: tune.jobs,
// or for 0, one per eight CPU threads, and at least one.
func (c *Config) TuneJobs() int {
	if c.Tune.Jobs > 0 {
		return c.Tune.Jobs
	}
	return max(1, runtime.NumCPU()/8)
}

// Segment is the segment duration. The config must be valid.
func (c *Config) Segment() time.Duration {
	d, _ := ParseOffset(c.SegmentDuration)
	return d
}

// RenditionNames returns rendition names ordered by encoder, then
// height, then name.
func (c *Config) RenditionNames() []string {
	names := make([]string, 0, len(c.Renditions))
	for n := range c.Renditions {
		names = append(names, n)
	}
	slices.SortFunc(names, func(a, b string) int {
		ra, rb := c.Renditions[a], c.Renditions[b]
		if r := strings.Compare(ra.Encoder, rb.Encoder); r != 0 {
			return r
		}
		if ra.Height != rb.Height {
			if ra.Height < rb.Height {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	return names
}

// Validate checks that the merged config is complete and consistent.
func (c *Config) Validate() error {
	if len(c.Sources) == 0 {
		return fmt.Errorf("no sources")
	}
	for label, src := range c.Sources {
		if src == "" {
			return fmt.Errorf("source %q: empty path", label)
		}
	}
	if c.Outdir == "" || c.Streamdir == "" {
		return fmt.Errorf("outdir and streamdir are required")
	}
	if err := c.Metadata.validate(); err != nil {
		return err
	}
	if d, err := ParseOffset(c.SegmentDuration); err != nil {
		return fmt.Errorf("segment_duration: %w", err)
	} else if d <= 0 {
		return fmt.Errorf("segment_duration: must be positive")
	}
	for name, e := range c.Encoders {
		switch {
		case e == nil || e.Codec == "":
			return fmt.Errorf("encoder %q: codec is required", name)
		case e.QualityFlag == "":
			return fmt.Errorf("encoder %q: quality_flag is required for codec %q", name, e.Codec)
		case !e.ToneMaps() && !e.SDROnly:
			return fmt.Errorf("encoder %q: tone_map: false needs sdr_only: true; without it, HDR is encoded as HDR", name)
		}
		if err := e.validateQuality(); err != nil {
			return fmt.Errorf("encoder %q: %w", name, err)
		}
		if err := e.HWDecode.validate(); err != nil {
			return fmt.Errorf("encoder %q: hwdecode: %w", name, err)
		}
	}
	if t := c.Thumbnails; t.Enabled && (t.Interval <= 0 || t.Height == 0 || t.Columns == 0 || t.Rows == 0) {
		return fmt.Errorf("thumbnails: interval, height, columns and rows must be positive")
	}
	if _, err := ParseOffset(c.Poster.Offset); err != nil {
		return fmt.Errorf("poster.offset: %w", err)
	}
	if len(c.Poster.Widths) == 0 || len(c.Poster.Formats) == 0 {
		return fmt.Errorf("poster: widths and formats are required")
	}
	for _, f := range c.Poster.Formats {
		if !slices.Contains(PosterFormats, f) {
			return fmt.Errorf("poster: unknown format %q (want one of %v)", f, PosterFormats)
		}
	}
	for _, f := range c.Poster.GainMapFormats {
		if !slices.Contains(GainMapFormats, f) {
			return fmt.Errorf("poster: gainmap_formats can't include %q (want some of %v)", f, GainMapFormats)
		}
	}
	if t := c.Tune; t.TargetVMAF <= 0 || t.TargetVMAF > 100 || t.Anchors < 2 {
		return fmt.Errorf("tune: target_vmaf must be in (0, 100] and anchors at least 2")
	}
	if c.Tune.Jobs < 0 {
		return fmt.Errorf("tune.jobs: must be 0 (automatic) or more")
	}
	if h := c.Tune.HDR; h.TargetVMAF < 0 || h.TargetVMAF > 100 {
		return fmt.Errorf("tune.hdr: target_vmaf must be in (0, 100]")
	} else if h.VMAFModel2160 != "" && h.VMAFModel == "" {
		return fmt.Errorf("tune.hdr: vmaf_model_2160 needs vmaf_model")
	}
	if c.Tune.Start != "" || c.Tune.Duration != "" {
		return fmt.Errorf("tune: start and duration are now ranges, a list of {start, duration}")
	}
	if len(c.Tune.Ranges) == 0 {
		return fmt.Errorf("tune.ranges: at least one range is needed")
	}
	for i, tr := range c.Tune.Ranges {
		if _, err := ParseOffset(tr.Start); err != nil {
			return fmt.Errorf("tune.ranges[%d].start: %w", i, err)
		}
		if d, err := ParseOffset(tr.Duration); err != nil {
			return fmt.Errorf("tune.ranges[%d].duration: %w", i, err)
		} else if d <= 0 {
			return fmt.Errorf("tune.ranges[%d].duration: must be positive", i)
		}
	}
	for name, t := range c.Publish.Targets {
		if t == nil || boolCount(t.Dir != "", t.Link != "", t.S3 != nil, t.Command != nil) != 1 {
			return fmt.Errorf("publish target %q: set exactly one of dir, link, s3 and command", name)
		}
		if t.Command != nil && t.Command.Name == "" {
			return fmt.Errorf("publish target %q: command.name is required", name)
		}
		if t.S3 != nil && t.S3.Bucket == "" {
			return fmt.Errorf("publish target %q: s3.bucket is required", name)
		}
	}
	for _, name := range c.Publish.To {
		if _, ok := c.Publish.Targets[name]; !ok {
			return fmt.Errorf("publish.to: no target named %q", name)
		}
	}
	files := c.Output == OutputFiles
	if !files && c.Output != OutputStream {
		return fmt.Errorf("output must be %q or %q, not %q", OutputStream, OutputFiles, c.Output)
	}
	if len(c.Renditions) == 0 && !(files && c.CopySources) {
		return fmt.Errorf("no renditions")
	}
	for name, r := range c.Renditions {
		if r == nil {
			return fmt.Errorf("rendition %q is empty", name)
		}
		e, ok := c.Encoders[r.Encoder]
		if !ok {
			return fmt.Errorf("rendition %q: unknown encoder %q", name, r.Encoder)
		}
		if r.TunedFor != "" && r.TunedCodec() != e.Codec {
			return fmt.Errorf("rendition %q: its quality was tuned for %s, but encoder %q is now %s; run videoencoder tune again, or remove its quality and tuned_for",
				name, r.TunedCodec(), r.Encoder, e.Codec)
		}
		if r.Height == 0 {
			return fmt.Errorf("rendition %q: height is required", name)
		}
		if r.Keep != "" && r.Keep != KeepOne && r.Keep != KeepAll {
			return fmt.Errorf("rendition %q: keep must be %q or %q, not %q", name, KeepOne, KeepAll, r.Keep)
		}
		if _, err := ParseBitrate(r.Bitrate); err != nil {
			return fmt.Errorf("rendition %q: %w", name, err)
		}
		if r.File != "" && !files {
			return fmt.Errorf("rendition %q: file is only for output: %s", name, OutputFiles)
		}
		if files && r.Keep == KeepAll {
			return fmt.Errorf("rendition %q: keep: all is only for streams; a file holds one encode", name)
		}
		if err := validateFile(r.File); err != nil {
			return fmt.Errorf("rendition %q: %w", name, err)
		}
		if h := r.HDR; h != nil {
			if _, err := ParseBitrate(h.Bitrate); err != nil {
				return fmt.Errorf("rendition %q: hdr: %w", name, err)
			}
			if h.TargetVMAF < 0 || h.TargetVMAF > 100 {
				return fmt.Errorf("rendition %q: hdr: target_vmaf must be in (0, 100]", name)
			}
		}
	}
	return c.validatePipelines()
}

// ParseOffset parses a time into the video: seconds ("72.5"), seconds
// with a unit ("1.5s"), or "[HH:]MM:SS[.ms]".
func ParseOffset(s string) (time.Duration, error) {
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return d, nil
	}
	parts := strings.Split(s, ":")
	if len(parts) > 3 {
		return 0, fmt.Errorf("bad time %q", s)
	}
	var total float64
	for i, p := range parts {
		f, err := strconv.ParseFloat(p, 64)
		if err != nil || f < 0 || (i > 0 && f >= 60) {
			return 0, fmt.Errorf("bad time %q", s)
		}
		total = total*60 + f
	}
	return time.Duration(total * float64(time.Second)), nil
}

// ParseBitrate parses "4M", "800k" or "1500000" as bits per second. An
// empty string is 0.
func ParseBitrate(s string) (uint64, error) {
	if s == "" {
		return 0, nil
	}
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "M"):
		mult, s = 1e6, strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "k"):
		mult, s = 1e3, strings.TrimSuffix(s, "k")
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("bad bitrate %q", s)
	}
	return uint64(f*mult + 0.5), nil
}

// boolCount is how many of bs are true.
func boolCount(bs ...bool) int {
	n := 0
	for _, b := range bs {
		if b {
			n++
		}
	}
	return n
}
