package config

import (
	"fmt"
	"math"
	"strconv"
)

// QualityScale is how an ffmpeg encoder's quality setting works: the
// flag that sets it, its useful range and step, a typical value, and
// which way is better.
type QualityScale struct {
	Flag    string
	Min     float64
	Max     float64
	Step    float64
	Default float64
	// HigherIsBetter is true for encoders where a larger number means
	// better quality, such as VideoToolbox's -q:v.
	HigherIsBetter bool
	// Log spaces settings by ratio rather than by Step: see
	// EncoderQuality.Scale.
	Log bool
}

// MinLogStep is the smallest log step: settings are rounded to four
// significant figures, which keep steps of 0.2% distinct.
const MinLogStep = 0.002

var qualityScales = map[string]QualityScale{
	"libx264":    {Flag: "-crf", Min: 10, Max: 40, Step: 0.1, Default: 20},
	"libx265":    {Flag: "-crf", Min: 10, Max: 40, Step: 0.1, Default: 20},
	"libsvtav1":  {Flag: "-crf", Min: 10, Max: 63, Step: 1, Default: 32},
	"libaom-av1": {Flag: "-crf", Min: 10, Max: 63, Step: 1, Default: 32},
	"librav1e":   {Flag: "-qp", Min: 20, Max: 255, Step: 1, Default: 80},
	// NVENC takes -cq:v in quarters: 33.0 to 33.2 all encode as 33.0,
	// 33.3 and 33.4 as 33.25, and so on, the same on every clip (H.264,
	// HEVC and AV1 on an RTX 4090), so finer steps only repeat encodes.
	"h264_nvenc":        {Flag: "-cq:v", Min: 15, Max: 51, Step: 0.25, Default: 28},
	"hevc_nvenc":        {Flag: "-cq:v", Min: 15, Max: 51, Step: 0.25, Default: 28},
	"av1_nvenc":         {Flag: "-cq:v", Min: 15, Max: 51, Step: 0.25, Default: 30},
	"h264_videotoolbox": {Flag: "-q:v", Min: 1, Max: 100, Step: 1, Default: 60, HigherIsBetter: true},
	"hevc_videotoolbox": {Flag: "-q:v", Min: 1, Max: 100, Step: 1, Default: 60, HigherIsBetter: true},
}

// DefaultQualityScale returns the quality scale of an ffmpeg encoder
// such as "libx265", if it's a known one.
func DefaultQualityScale(codec string) (QualityScale, bool) {
	q, ok := qualityScales[codec]
	return q, ok
}

// validateQuality checks e's quality_scale, and that cap_bitrate
// doesn't pass flags the quality setting already does.
func (e *Encoder) validateQuality() error {
	if e.CapBitrate && e.QualityFlag == "-b:v" {
		return fmt.Errorf("cap_bitrate passes -b:v, which is already the quality flag")
	}
	q := e.QualityScale
	if q == nil {
		return nil
	}
	if q.Scale != "" && q.Scale != "linear" && q.Scale != "log" {
		return fmt.Errorf("quality_scale.scale must be linear or log, not %q", q.Scale)
	}
	s, _, ok := e.Scale()
	switch {
	case !ok:
		return fmt.Errorf("quality_scale needs min < max and a positive step for %s", e.QualityFlag)
	case s.Log && s.Min <= 0:
		return fmt.Errorf("a log quality_scale needs a positive min")
	case s.Log && s.Step < MinLogStep:
		return fmt.Errorf("a log quality_scale.step must be at least %g", MinLogStep)
	}
	seen := map[string]bool{e.QualityFlag: true}
	for _, l := range q.Linked {
		switch {
		case l.Flag == "":
			return fmt.Errorf("quality_scale.linked needs a flag")
		case l.Factor <= 0:
			return fmt.Errorf("quality_scale.linked %s needs a positive factor", l.Flag)
		case seen[l.Flag]:
			return fmt.Errorf("quality_scale.linked %s repeats a quality flag", l.Flag)
		case e.CapBitrate && (l.Flag == "-maxrate" || l.Flag == "-bufsize"):
			return fmt.Errorf("quality_scale.linked %s: cap_bitrate passes it too", l.Flag)
		}
		seen[l.Flag] = true
	}
	return nil
}

// QualityArgs are the flags that give e quality q: its quality flag,
// then each linked flag at q times its factor.
func (e *Encoder) QualityArgs(q float64) []string {
	args := []string{e.QualityFlag, strconv.FormatFloat(q, 'f', -1, 64)}
	if e.QualityScale != nil {
		for _, l := range e.QualityScale.Linked {
			args = append(args, l.Flag, strconv.FormatFloat(math.Round(q*l.Factor), 'f', -1, 64))
		}
	}
	return args
}

// QualityFlags are e's quality flag and its linked flags.
func (e *Encoder) QualityFlags() []string {
	flags := []string{e.QualityFlag}
	if e.QualityScale != nil {
		for _, l := range e.QualityScale.Linked {
			flags = append(flags, l.Flag)
		}
	}
	return flags
}
