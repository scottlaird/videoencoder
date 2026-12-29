// Package plan turns a source video into the ffmpeg jobs that encode
// its renditions, audio and poster.
package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
	"github.com/scottlaird/videoencoder/internal/fileid"
	"github.com/scottlaird/videoencoder/internal/gainmap"
	"github.com/scottlaird/videoencoder/internal/probe"
)

// Target is one rendition to encode. Width is filled in by Filter.
type Target struct {
	Name          string // rendition name
	EncoderName   string
	Encoder       config.Encoder
	Width, Height uint64
	Quality       float64
	Bitrate       uint64
	Args          []string
	// HDRQuality and HDRBitrate replace Quality and Bitrate for HDR
	// encodes; see ForHDR.
	HDRQuality float64
	HDRBitrate uint64
	// Segment is the stream's segment duration: every encode gets a
	// keyframe at each multiple of it. GOP is the frames in one
	// segment at the source's frame rate, set by Filter, and 0 if
	// that's unknown.
	Segment time.Duration
	GOP     uint64
	// Pin is the class of device its quality was tuned on, for a
	// hardware encoder tuned on a cluster: its jobs' Pin.
	Pin string
	// File is the rendition's file name in a files output, with
	// {rendition}, {source} and {height} still to fill in, or "" for a
	// stream. Its extension is the encode's, and the encode carries
	// the source's audio, encoded with Audio.
	File  string
	Audio []string
}

// FileFor is t's File for an encode, in tone, of the source labeled
// source.
func (t *Target) FileFor(source string, tone probe.Tone) string {
	return strings.NewReplacer("{rendition}", t.Name, "{source}", source, "{tone}", string(tone), "{height}", strconv.FormatUint(t.Height, 10),
		"{resolution}", resolution(t.Width, t.Height)).Replace(t.File)
}

// resolution is the everyday name of a video's size, such as "8K",
// "4K" or "1080p".
func resolution(w, h uint64) string {
	if w < 3000 {
		return fmt.Sprintf("%dp", h)
	}
	return fmt.Sprintf("%.0fK", float64(w)/960)
}

// ForHDR returns t as it encodes an HDR source to HDR, with its HDR
// quality and bitrate.
func (t *Target) ForHDR() *Target {
	h := *t
	h.Quality, h.Bitrate = t.HDRQuality, t.HDRBitrate
	return &h
}

type Targets []*Target

// FromConfig returns the rendition ladder of c, ordered by encoder and
// height.
func FromConfig(c *config.Config) (Targets, error) {
	var t Targets
	for _, name := range c.RenditionNames() {
		r := c.Renditions[name]
		bitrate, err := config.ParseBitrate(r.Bitrate)
		if err != nil {
			return nil, fmt.Errorf("rendition %q: %w", name, err)
		}
		hdrBitrate, err := config.ParseBitrate(r.HDRBitrate())
		if err != nil {
			return nil, fmt.Errorf("rendition %q: hdr: %w", name, err)
		}
		tg := &Target{
			Name:        name,
			EncoderName: r.Encoder,
			Encoder:     *c.Encoders[r.Encoder],
			Height:      r.Height,
			Quality:     r.Quality,
			Bitrate:     bitrate,
			Args:        r.Args,
			HDRQuality:  r.HDRQuality(),
			HDRBitrate:  hdrBitrate,
			Segment:     c.Segment(),
			Pin:         r.TunedDevice(),
		}
		if c.Output == config.OutputFiles {
			// A file isn't segmented, so it needs no keyframes at
			// segment boundaries.
			tg.Segment = 0
			tg.File = r.File
			tg.Audio = tg.Encoder.AudioArgs
			if tg.Audio == nil {
				tg.Audio = config.DefaultAudioArgs
			}
		}
		t = append(t, tg)
	}
	return t, nil
}

// Filter fits the ladder to a source: it drops targets taller than the
// source and computes each target's width from the source aspect
// ratio. A codec whose ladder stops short of the source height gets
// one extra rendition at full source resolution instead of an upscale.
// Targets must be in ascending height order within each encoder.
func (targets Targets) Filter(vd probe.VideoData) Targets {
	filtered := Targets{}
	maxHeight := make(map[string]uint64)

	for _, t := range targets {
		nt := *t
		switch {
		case t.Height <= vd.Height:
			nt.Width = scaledWidth(vd, t.Height)
		case maxHeight[t.EncoderName] < vd.Height:
			nt.Width, nt.Height = vd.Width, vd.Height
		default:
			continue
		}
		nt.GOP = gopFrames(vd.FPS, t.Segment)
		filtered = append(filtered, &nt)
		maxHeight[t.EncoderName] = max(maxHeight[t.EncoderName], nt.Height)
	}
	return filtered
}

// gopFrames is the number of frames in one segment at fps, rounded up
// so that an encoder's own longest interval never cuts a segment
// short; or 0 if either is unknown.
func gopFrames(fps float64, segment time.Duration) uint64 {
	if fps <= 0 || segment <= 0 {
		return 0
	}
	return uint64(math.Ceil(fps*segment.Seconds() - 1e-6))
}

// keyframeArgs force a keyframe at every multiple of t.Segment and
// pass t.Encoder.GOPArgs with {gop} filled in, if t.GOP is known.
func (t *Target) keyframeArgs() []string {
	if t.Segment <= 0 {
		return nil
	}
	var args []string
	if t.GOP > 0 {
		gop := strconv.FormatUint(t.GOP, 10)
		for _, a := range t.Encoder.GOPArgs {
			args = append(args, strings.ReplaceAll(a, "{gop}", gop))
		}
	}
	secs := strconv.FormatFloat(t.Segment.Seconds(), 'f', -1, 64)
	return append(args, "-force_key_frames", "expr:gte(t,n_forced*"+secs+")")
}

// scaledWidth keeps the source aspect ratio at height, rounded to an
// even number because the encoders reject odd widths.
func scaledWidth(vd probe.VideoData, height uint64) uint64 {
	w := uint64(float64(vd.Width)*float64(height)/float64(vd.Height) + 0.5)
	return w &^ 1
}

// Source is one input file of a video.
type Source struct {
	Label string // from the config's sources map
	Path  string
	// Codec is its video codec, by ffmpeg's name, or "" if unknown, which
	// rules out decoding it on a GPU.
	Codec string
	// ID identifies the file's content and modification time, so a
	// replaced or re-exported source rebuilds everything made from it.
	ID string
}

// NewSource identifies the file at path.
func NewSource(label, path string) (Source, error) {
	content, err := fileid.Content(path)
	if err != nil {
		return Source{}, fmt.Errorf("source %q: %w", label, err)
	}
	st, err := os.Stat(path)
	if err != nil {
		return Source{}, err
	}
	return Source{Label: label, Path: path, ID: fmt.Sprintf("%s-%d", content, st.ModTime().Unix())}, nil
}

// baseCommand is the shared part of an encode's command, with inputArgs
// just before the input.
func baseCommand(infile string, inputArgs ...string) []string {
	base := []string{"ffmpeg", "-loglevel", "warning", "-stats", "-y"}
	base = append(base, inputArgs...)
	return append(base, "-i", infile)
}

// keyLength is how much of the build key goes in file names.
const keyLength = 10

// newJob makes a job whose output is named "<stem>.<key><ext>" in
// outdir, with the standard base command.
func newJob(src Source, outdir, slot, stem, ext string, args []string) *ffmpeg.Job {
	return newJobWithBase(src, baseCommand(src.Path), outdir, slot, stem, ext, args)
}

// newJobWithBase is newJob with a given base command, which must end
// with the input path. The key covers the source's identity and every
// argument, with the input path left out so moving the source doesn't
// rebuild.
func newJobWithBase(src Source, base []string, outdir, slot, stem, ext string, args []string) *ffmpeg.Job {
	h := sha256.New()
	fmt.Fprintf(h, "build/v1\x00%s", src.ID)
	for _, a := range base[:len(base)-1] {
		fmt.Fprintf(h, "\x00%s", a)
	}
	for _, a := range args {
		fmt.Fprintf(h, "\x00%s", a)
	}
	key := hex.EncodeToString(h.Sum(nil))[:keyLength]
	return &ffmpeg.Job{
		Input:  src.Path,
		Output: filepath.Join(outdir, stem+"."+key+ext),
		Base:   base,
		Args:   args,
		Slot:   slot,
		Key:    key,
		Source: src.ID,
	}
}

// Job returns the ffmpeg job that encodes src to t under outdir, as
// "<rendition>.<source label>.<key>.mp4", or with File's extension for
// a files output, whose encodes carry their audio.
//
// With toneMap, src is HDR and is tone-mapped to BT.709 SDR first, for
// encoders that only make SDR (see config.Encoder.SDROnly).
//
// A source that t's encoder can decode on the GPU is (see
// config.HWDecode), unless it's tone-mapped, which only the CPU does.
func (t *Target) Job(src Source, outdir string, toneMap bool) *ffmpeg.Job {
	vf := Scale(t.Width, t.Height)
	if toneMap {
		vf = ToneMapSDR + "," + vf
	}
	encArgs, extraArgs := t.Encoder.Args, t.Encoder.ExtraArgs
	var inputArgs []string
	if hw := t.Encoder.HWDecode; hw.Decodes(src.Codec) && !toneMap {
		// If the GPU can't decode this file after all, ffmpeg may write
		// no frames and still succeed; have it fail instead.
		inputArgs = append([]string{"-abort_on", "empty_output_stream"}, hw.InputArgs...)
		vf = strings.NewReplacer("{width}", strconv.FormatUint(t.Width, 10), "{height}", strconv.FormatUint(t.Height, 10)).Replace(hw.Filter)
		encArgs, extraArgs = withoutPixFmt(encArgs), withoutPixFmt(extraArgs)
	}
	args := []string{"-vf", vf, "-c:v", t.Encoder.Codec}
	args = append(args, encArgs...)
	args = append(args, t.keyframeArgs()...)
	args = append(args, extraArgs...)
	if toneMap {
		args = append(args, "-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709")
	}
	args = append(args, t.Encoder.QualityArgs(t.Quality)...)
	if t.Encoder.CapBitrate && t.Bitrate > 0 {
		burst := fmt.Sprint(t.Bitrate * 3 / 2)
		args = append(args, "-b:v", fmt.Sprint(t.Bitrate), "-maxrate", burst, "-bufsize", burst)
	}
	args = append(args, t.Args...)
	ext := ".mp4"
	if t.File != "" {
		ext = filepath.Ext(t.File)
		args = append(args, t.Audio...)
	} else {
		args = append(args, "-an")
	}
	j := newJobWithBase(src, baseCommand(src.Path, inputArgs...), outdir, src.Label+"/"+t.Name, t.Name+"."+src.Label, ext, args)
	j.InputArgs = inputArgs
	j.Pin = t.Pin
	return j
}

// withoutPixFmt is args without any -pix_fmt option.
func withoutPixFmt(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-pix_fmt" || args[i] == "-pix_fmt:v" {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// SeekThumbnailJob writes src's seek-thumbnail tiles into a
// "thumbs.<key>" directory as tile-1.jpg, tile-2.jpg, ...: one frame
// every t.Interval seconds, t.Height high, tiled t.Columns x t.Rows.
// The tiles are SDR JPEGs; an HDR src is tone-mapped, as SDR posters
// are, so pass an SDR source when there is one.
func SeekThumbnailJob(t config.Thumbnails, vd probe.VideoData, src Source, outdir string) *ffmpeg.Job {
	// select, unlike fps, takes the first frame even when the video is
	// shorter than one interval. MJPEG needs full-range YUV.
	filter := fmt.Sprintf(`select='isnan(prev_selected_t)+gte(t-prev_selected_t\,%s)',`,
		strconv.FormatFloat(t.Interval, 'f', -1, 64))
	if vd.Tone() == probe.HDR {
		filter += ToneMapSDR + ","
	}
	filter += fmt.Sprintf("%s:%s,format=yuv420p,tile=%dx%d", Scale(scaledWidth(vd, t.Height), t.Height), fullRange, t.Columns, t.Rows)
	j := newJob(src, outdir, "thumbs", "thumbs", "", []string{
		"-vf", filter,
		"-fps_mode", "vfr",
		"-q:v", "5",
		"-f", "image2",
		"-start_number", "1",
	})
	j.Output = filepath.Join(j.Output, "tile-%d.jpg")
	return j
}

// ThumbWidth is the width of each seek thumbnail of vd.
func ThumbWidth(t config.Thumbnails, vd probe.VideoData) uint64 { return scaledWidth(vd, t.Height) }

// AudioJob extracts the audio of src.
func AudioJob(src Source, outdir string) *ffmpeg.Job {
	return newJob(src, outdir, "audio", "audio", ".mp4", []string{"-vn"})
}

// Poster is one poster image to make.
type Poster struct {
	Job           *ffmpeg.Job
	Source        string // label of the source it's taken from
	Tone          probe.Tone
	Format        string
	Width, Height uint64
}

// Encoder settings for gain-mapped posters, chosen by measurement (see
// DESIGN.md). They are part of each poster's key, so changing them
// rebuilds the posters.
//
// --ignore-profile makes avifgainmaputil take color only from the
// --cicp flags. Otherwise libavif 1.4 takes the base's from ffmpeg's
// PNG cICP chunk (BT.709 transfer, not the sRGB the JPEG path assumes),
// and 1.3, which doesn't read cICP, builds an ICC profile from the
// gAMA and cHRM chunks and then refuses to compute a gain map.
var (
	GainMapJPEGQuality = gainmap.Quality{Base: 85, GainMap: 70}
	GainMapAVIFArgs    = []string{"-q", "55", "--qgain-map", "50", "--yuv-gain-map", "400", "-s", "6", "--ignore-profile"}
)

// GainMapPoster is a gain-mapped poster: an SDR base taken from SDR
// (tone-mapped first if ToneMap is set) and a gain map that brightens
// it to HDR. It isn't a single ffmpeg job, so it has its own key.
type GainMapPoster struct {
	Slot, Key, Output string
	SDR, HDR          Source
	ToneMap           bool
	Offset            string
	Format            string
	Width, Height     uint64
}

// SourceID combines the identities of both inputs, for the manifest.
func (g *GainMapPoster) SourceID() string { return g.SDR.ID + "+" + g.HDR.ID }

// SDRFilter is the ffmpeg filter giving the SDR base at the poster's
// size, as 8-bit RGB.
func (g *GainMapPoster) SDRFilter() string {
	f := Scale(g.Width, g.Height) + ",format=rgb24"
	if g.ToneMap {
		f = ToneMapSDR + "," + f
	}
	return f
}

// HDRLinearFilter gives the HDR rendition as planar float RGB in linear
// light with BT.709 primaries, scaled so that 203 nits, the BT.2408
// reference white, is 1.0, matching SDR white.
func (g *GainMapPoster) HDRLinearFilter() string {
	return Scale(g.Width, g.Height) + ",zscale=t=linear:npl=203,format=gbrpf32le,zscale=p=bt709,format=gbrpf32le"
}

// HDRFilter gives the HDR rendition as 16-bit RGB, still PQ/BT.2020.
func (g *GainMapPoster) HDRFilter() string {
	return Scale(g.Width, g.Height) + ",format=rgb48be"
}

// GainMapPosters returns the gain-mapped posters for p, with the SDR
// base from sdr (whose video is sdrVD) and the HDR rendition from hdr.
// If sdr is the HDR source itself, the base is tone-mapped.
func GainMapPosters(p config.Poster, sdr Source, sdrVD probe.VideoData, hdr Source, outdir string) []GainMapPoster {
	toneMap := sdrVD.Tone() == probe.HDR
	var out []GainMapPoster
	for _, w := range posterWidths(p, sdrVD) {
		h := uint64(float64(sdrVD.Height)*float64(w)/float64(sdrVD.Width)+0.5) &^ 1
		for _, f := range p.GainMapFormats {
			hsh := sha256.New()
			fmt.Fprintf(hsh, "gainmap/v1\x00%s\x00%s\x00%v\x00%s\x00%s\x00%d\x00%d\x00%+v\x00%q\x00%v",
				sdr.ID, hdr.ID, toneMap, p.Offset, f, w, h, GainMapJPEGQuality, GainMapAVIFArgs, gainmap.MaxHeadroom)
			key := hex.EncodeToString(hsh.Sum(nil))[:keyLength]
			out = append(out, GainMapPoster{
				Slot:    fmt.Sprintf("poster/gainmap-%d-%s", w, f),
				Key:     key,
				Output:  filepath.Join(outdir, fmt.Sprintf("poster-gainmap-%d.%s.%s", w, key, f)),
				SDR:     sdr,
				HDR:     hdr,
				ToneMap: toneMap,
				Offset:  p.Offset,
				Format:  f,
				Width:   w,
				Height:  h,
			})
		}
	}
	return out
}

// posterWidths returns p's widths that fit vd, plus vd's own width,
// in ascending order.
func posterWidths(p config.Poster, vd probe.VideoData) []uint64 {
	widths := slices.DeleteFunc(slices.Clone(p.Widths), func(w uint64) bool { return w > vd.Width })
	widths = append(widths, vd.Width)
	slices.Sort(widths)
	return slices.Compact(widths)
}

// Scale is the filter that resizes video to w x h, for renditions and
// everything judged against them: tune's references and encbench's
// scaled samples. Lanczos keeps more detail than ffmpeg's default
// bicubic, at a cost that's negligible next to encoding.
func Scale(w, h uint64) string {
	return fmt.Sprintf("scale=%d:%d:flags=lanczos", w, h)
}

// ToneMapSDR converts HDR (PQ or HLG) to BT.709 SDR.
const ToneMapSDR = "zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv"

// Posters returns the jobs for p's poster images in tone, taken from
// src (whose video is vd). An SDR poster from an HDR source is tone
// mapped. HDR posters are AVIF only. Widths larger than the source are
// dropped, and the source's own width is always included.
func Posters(p config.Poster, src Source, vd probe.VideoData, tone probe.Tone, outdir string) []Poster {
	base := []string{"ffmpeg", "-loglevel", "warning", "-y", "-ss", p.Offset, "-i", src.Path}
	widths := posterWidths(p, vd)
	fromHDR := vd.Tone() == probe.HDR

	var out []Poster
	for _, w := range widths {
		h := uint64(float64(vd.Height)*float64(w)/float64(vd.Width)+0.5) &^ 1
		for _, f := range p.Formats {
			if tone == probe.HDR && f != "avif" {
				continue
			}
			args := posterArgs(tone, fromHDR, f, w, h)
			stem := fmt.Sprintf("poster-%s-%d", strings.ToLower(string(tone)), w)
			slot := fmt.Sprintf("poster/%s-%d-%s", strings.ToLower(string(tone)), w, f)
			out = append(out, Poster{
				Job:    newJobWithBase(src, base, outdir, slot, stem, "."+f, args),
				Source: src.Label,
				Tone:   tone,
				Format: f,
				Width:  w,
				Height: h,
			})
		}
	}
	return out
}

// The images Artwork makes, named as media servers want their files.
const (
	ArtworkPoster     = "poster"
	ArtworkBackground = "background"
)

// Artwork returns the jobs for a media server's images of src (whose
// video is vd): an upright poster and a wide background, cropped from
// the middle of the frame at offset, or halfway through a video that's
// shorter. They are SDR, tone-mapped if src is HDR. The last part of
// each job's slot is the image's name.
func Artwork(offset string, src Source, vd probe.VideoData, outdir string) []Poster {
	if off, _ := config.ParseOffset(offset); vd.Duration > 0 && off >= vd.Duration {
		offset = strconv.FormatFloat(vd.Duration.Seconds()/2, 'f', 3, 64)
	}
	base := []string{"ffmpeg", "-loglevel", "warning", "-y", "-ss", offset, "-i", src.Path}
	var out []Poster
	for _, a := range []struct {
		name string
		w, h uint64
	}{{ArtworkPoster, 1000, 1500}, {ArtworkBackground, 1920, 1080}} {
		vf := fmt.Sprintf("%s:force_original_aspect_ratio=increase:%s,crop=%d:%d,format=yuv420p", Scale(a.w, a.h), fullRange, a.w, a.h)
		if vd.Tone() == probe.HDR {
			vf = ToneMapSDR + "," + vf
		}
		args := []string{"-vf", vf, "-frames:v", "1", "-update", "1", "-c:v", "mjpeg", "-q:v", "3",
			"-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709"}
		out = append(out, Poster{
			Job:    newJobWithBase(src, base, outdir, "artwork/"+a.name, "artwork-"+a.name, ".jpg", args),
			Source: src.Label, Tone: probe.SDR, Format: "jpg", Width: a.w, Height: a.h,
		})
	}
	return out
}

// fullRange is the scale option that converts to the full-range YUV
// that JPEG needs. The yuvj pixel formats did the same, but ffmpeg has
// deprecated them, and swscale warns about them on every use.
const fullRange = "out_range=full"

func posterArgs(tone probe.Tone, fromHDR bool, format string, w, h uint64) []string {
	var filters []string
	if tone == probe.SDR && fromHDR {
		filters = append(filters, ToneMapSDR)
	}
	scale := Scale(w, h)
	pixFmt := map[bool]string{false: "yuv420p", true: "yuv420p10le"}[tone == probe.HDR]
	if format == "jpg" {
		scale += ":" + fullRange
	}
	filters = append(filters, scale, "format="+pixFmt)

	args := []string{"-vf", strings.Join(filters, ","), "-frames:v", "1", "-update", "1"}
	switch format {
	case "avif":
		args = append(args, "-c:v", "libaom-av1", "-still-picture", "1", "-crf", "30", "-cpu-used", "6")
	case "jpg":
		args = append(args, "-q:v", "3")
	case "webp":
		args = append(args, "-c:v", "libwebp", "-quality", "80")
	}
	if tone == probe.HDR {
		args = append(args, "-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc")
	} else {
		args = append(args, "-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709")
	}
	return args
}
