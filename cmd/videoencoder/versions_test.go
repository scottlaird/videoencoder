package main

import (
	"fmt"
	"slices"
	"testing"

	"github.com/scottlaird/videoencoder/internal/plan"
	"github.com/scottlaird/videoencoder/internal/probe"
)

func TestFitLadder(t *testing.T) {
	sdr := func(w, h uint64) probe.VideoData { return probe.VideoData{Width: w, Height: h, ColorTransfer: "bt709"} }
	hdr := func(w, h uint64) probe.VideoData {
		return probe.VideoData{Width: w, Height: h, ColorTransfer: "smpte2084"}
	}
	ladder := plan.Targets{
		{Name: "hd", EncoderName: "h264", Height: 1080},
		{Name: "4k", EncoderName: "h265", Height: 2160},
		{Name: "8k", EncoderName: "h265", Height: 4320},
	}
	perSource := plan.Targets{{Name: "each", EncoderName: "h265", Height: 2160, File: "{name}.{source}.mp4"}}
	for _, tc := range []struct {
		name   string
		ladder plan.Targets
		vds    []probe.VideoData
		want   []string
	}{
		{"4K SDR, 4K HDR and 8K HDR", ladder,
			[]probe.VideoData{hdr(3840, 2160), hdr(7680, 4320), sdr(3840, 2160)},
			[]string{"hd 1920x1080,4k 3840x2160", "8k 7680x4320", "hd 1920x1080,4k 3840x2160"}},
		{"only 8K", ladder, []probe.VideoData{sdr(7680, 4320)}, []string{"hd 1920x1080,4k 3840x2160,8k 7680x4320"}},
		{"nothing is upscaled for another tone's sake", ladder,
			[]probe.VideoData{hdr(3840, 2160), sdr(1920, 1080)},
			[]string{"hd 1920x1080,4k 3840x2160", "hd 1920x1080,4k 1920x1080"}},
		{"each rendition has its source's shape", ladder,
			[]probe.VideoData{sdr(7680, 4320), sdr(4096, 2160)},
			[]string{"8k 7680x4320", "hd 2048x1080,4k 4096x2160"}},
		{"the first of two alike", ladder,
			[]probe.VideoData{sdr(1920, 1080), sdr(1920, 1080)}, []string{"hd 1920x1080,4k 1920x1080", ""}},
		{"a file for each source", perSource,
			[]probe.VideoData{sdr(7680, 4320), sdr(1920, 1080)}, []string{"each 3840x2160", "each 1920x1080"}},
	} {
		var got []string
		for _, ts := range fitLadder(tc.ladder, tc.vds) {
			s := ""
			for i, t := range ts {
				if i > 0 {
					s += ","
				}
				s += fmt.Sprintf("%s %dx%d", t.Name, t.Width, t.Height)
			}
			got = append(got, s)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}
