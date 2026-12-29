package master

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

// needsOf estimates what an ffmpeg command needs from the worker that
// runs it, from its arguments: the encoders each output uses, and the
// threads, memory and device sessions they take. args follow the tool
// name, and isOutput picks out the output paths that end each output's
// options. mem is how much memory a software encoder takes at a height;
// nil means memoryFor.
//
// The estimates are rough by design: enough to keep an 8K AV1 ladder
// off a small host and to run a few small tasks side by side. Later
// they're corrected by what workers report.
func needsOf(args []string, isOutput func(string) bool, mem func(encoder string, height int) float64) api.Needs {
	if mem == nil {
		mem = memoryFor
	}
	r := api.Resources{Threads: 2, MemoryGB: 1, Sessions: map[string]int{}} // decoding the input
	encoders := map[string]bool{}
	start := 0
	for i, a := range args {
		if !isOutput(a) {
			continue
		}
		o := outputOf(args[start:i])
		start = i + 1
		if o.video != "" {
			encoders[o.video] = true
		}
		if o.audio != "" {
			encoders[o.audio] = true
		}
		switch {
		case o.video == "":
			r.Threads++
			r.MemoryGB += 0.2
		case o.still:
			r.Threads++
			r.MemoryGB += 0.3
		case api.DeviceKind(o.video) != "":
			r.Sessions[api.DeviceKind(o.video)]++
			r.Threads++
			r.MemoryGB += 0.5
		default:
			r.Threads += threadsFor(o.height)
			r.MemoryGB += mem(o.video, o.height)
		}
	}
	if len(r.Sessions) == 0 {
		r.Sessions = nil
	}
	r.MemoryGB = math.Round(r.MemoryGB*10) / 10
	var encs []string
	for e := range encoders {
		encs = append(encs, e)
	}
	slices.Sort(encs)
	return api.Needs{Encoders: encs, Resources: r}
}

// outputOpts is what one output's options say about it.
type outputOpts struct {
	video, audio string // encoders; "" if none, or copied
	height       int    // 0 if unknown
	still        bool   // a single frame: a poster
}

// scaleRE matches the software scaler's size and hardware ones', such
// as vpp_qsv=w=3840:h=2160.
var scaleRE = regexp.MustCompile(`(?:scale|scale_\w+|vpp_\w+)=(?:w=)?(-?\d+):(?:h=)?(-?\d+)`)

func outputOf(opts []string) outputOpts {
	var o outputOpts
	codec := func(v string) string {
		if v == "copy" {
			return ""
		}
		return v
	}
	for i := 0; i+1 < len(opts); i++ {
		flag, v := opts[i], opts[i+1]
		name, spec, _ := strings.Cut(flag, ":")
		switch {
		case (name == "-c" || name == "-codec") && strings.HasPrefix(spec, "v"), flag == "-vcodec":
			o.video = codec(v)
		case (name == "-c" || name == "-codec") && strings.HasPrefix(spec, "a"), flag == "-acodec":
			o.audio = codec(v)
		case flag == "-c" || flag == "-codec":
			o.video = codec(v)
		case name == "-vf" || name == "-filter" && strings.HasPrefix(spec, "v") || name == "-filter_complex":
			if m := scaleRE.FindStringSubmatch(v); m != nil {
				w, _ := strconv.Atoi(m[1])
				h, _ := strconv.Atoi(m[2])
				if h <= 0 && w > 0 {
					h = w * 9 / 16
				}
				o.height = h
			}
		case flag == "-s":
			if _, h, ok := strings.Cut(v, "x"); ok {
				o.height, _ = strconv.Atoi(h)
			}
		case name == "-frames" && v == "1", flag == "-vframes" && v == "1":
			o.still = true
		case flag == "-vn":
			o.video = ""
		}
	}
	// -vn takes no value: look for it anywhere.
	if slices.Contains(opts, "-vn") {
		o.video = ""
	}
	return o
}

// threadsFor is how many threads a software encode at height keeps
// busy: about 16 at 4K, scaling with the frame's height.
func threadsFor(height int) float64 {
	if height <= 0 {
		height = 1080
	}
	return max(2, math.Round(16*float64(height)/2160))
}

// memoryFor is roughly how much memory a software encoder uses at
// height, in GB: its use at 4K, scaled by the frame's area.
func memoryFor(encoder string, height int) float64 {
	if height <= 0 {
		height = 1080
	}
	at4K := 2.0
	switch {
	case strings.Contains(encoder, "svtav1"):
		at4K = 6
	case strings.Contains(encoder, "aom") || strings.Contains(encoder, "rav1e"):
		at4K = 4
	case strings.Contains(encoder, "x265"):
		at4K = 3
	case strings.Contains(encoder, "x264"):
		at4K = 1.5
	}
	area := math.Pow(float64(height)/2160, 2)
	return 0.3 + at4K*area
}
