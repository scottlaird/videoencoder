package main

import (
	"log/slog"
	"math"
	"strings"

	"github.com/scottlaird/videoencoder/internal/plan"
	"github.com/scottlaird/videoencoder/internal/probe"
)

// sourceFor picks the source for output height pixels tall from those of
// vds that are HDR, or that aren't: the shortest that's at least that
// tall, or else the tallest, and the first of equals. It returns -1 if
// there are none of that tone.
func sourceFor(vds []probe.VideoData, hdr bool, height uint64) int {
	best := -1
	for i, vd := range vds {
		if (vd.Tone() == probe.HDR) != hdr {
			continue
		}
		if best < 0 {
			best = i
			continue
		}
		have := vds[best].Height
		if have < height && vd.Height > have || vd.Height >= height && vd.Height < have {
			best = i
		}
	}
	return best
}

// fitLadder fits ladder to the sources described by vds, giving the
// renditions to make from each. Sources of one tone are versions of the
// same video at different sizes, so each rendition is made from only one
// of them, the one sourceFor picks. A file with {source} in its name is
// made from every source.
func fitLadder(ladder plan.Targets, vds []probe.VideoData) []plan.Targets {
	var shared, each plan.Targets
	for _, t := range ladder {
		if strings.Contains(t.File, "{source}") {
			each = append(each, t)
		} else {
			shared = append(shared, t)
		}
	}
	out := make([]plan.Targets, len(vds))
	for _, hdr := range []bool{false, true} {
		tallest := sourceFor(vds, hdr, math.MaxUint64)
		if tallest < 0 {
			continue
		}
		for _, t := range shared.Filter(vds[tallest]) {
			i := sourceFor(vds, hdr, t.Height)
			// Again, for this source's shape and frame rate.
			out[i] = append(out[i], plan.Targets{t}.Filter(vds[i])...)
		}
	}
	for i, vd := range vds {
		out[i] = append(out[i], each.Filter(vd)...)
	}
	return out
}

// warnUnused warns of b's sources that nothing is made from because
// another has the same height and dynamic range.
func (b *built) warnUnused(video string) {
	for i, js := range b.perSource {
		for j := range i {
			if len(js) == 0 && len(b.perSource[j]) > 0 &&
				b.vds[i].Tone() == b.vds[j].Tone() && b.vds[i].Height == b.vds[j].Height {
				slog.Warn("Two sources have the same height and dynamic range, so only one is used", "video", video,
					"used", b.sources[j].Path, "unused", b.sources[i].Path)
				break
			}
		}
	}
}
