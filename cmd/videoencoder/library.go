package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/scottlaird/videoencoder/internal/config"
	"github.com/scottlaird/videoencoder/internal/plan"
	"github.com/scottlaird/videoencoder/internal/probe"
)

// artwork returns the jobs for a library's images. They're SDR, from
// the SDR source or tone-mapped if there's only an HDR one.
func artwork(r *config.Resolved, sources []plan.Source, vds []probe.VideoData) []plan.Poster {
	i, _ := toneSources(vds)
	return plan.Artwork(r.Poster.Offset, sources[i], vds[i], r.Outdir)
}

// placeLibrary puts r's metadata and artwork beside its placed files,
// in every folder that holds one, and returns the names it wrote.
func placeLibrary(r *config.Resolved, posters []plan.Poster, placed []placement) ([]string, error) {
	files := map[string][]byte{}
	images := map[string][]byte{}
	if r.Library.Artwork {
		for _, p := range posters {
			b, err := os.ReadFile(p.Job.Result())
			if err != nil {
				return nil, fmt.Errorf("reading artwork: %w", err)
			}
			images[path.Base(p.Job.Slot)] = b
		}
	}
	var info []byte
	if r.Library.NFO {
		var err error
		if info, err = nfo(r); err != nil {
			return nil, err
		}
	}
	for _, p := range placed {
		dir := path.Dir(filepath.ToSlash(p.file))
		if info != nil {
			files[path.Join(dir, "movie.nfo")] = info
		}
		for name, b := range images {
			files[path.Join(dir, name+".jpg")] = b
		}
		if b := images[plan.ArtworkPoster]; b != nil {
			// Without a poster of its own, Plex may give an HDR file one
			// of its frames, washed out.
			file := path.Base(filepath.ToSlash(p.file))
			files[path.Join(dir, strings.TrimSuffix(file, path.Ext(file))+".jpg")] = b
		}
	}
	var names []string
	for name, data := range files {
		if err := writeChanged(filepath.Join(r.Streamdir, filepath.FromSlash(name)), data); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

// writeChanged writes data to path unless it's already there, so that
// media servers don't see a change where there is none.
func writeChanged(path string, data []byte) error {
	old, err := os.ReadFile(path)
	if err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeAtomic(path, data)
}

// movieNFO is the part of Kodi's movie.nfo format, which Plex reads
// too, that Metadata fills in.
type movieNFO struct {
	XMLName   xml.Name `xml:"movie"`
	Title     string   `xml:"title"`
	SortTitle string   `xml:"sorttitle"`
	Tagline   string   `xml:"tagline,omitempty"`
	Plot      string   `xml:"plot,omitempty"`
	Premiered string   `xml:"premiered,omitempty"`
	Year      string   `xml:"year,omitempty"`
	Genres    []string `xml:"genre"`
	Country   string   `xml:"country,omitempty"`
	Tags      []string `xml:"tag"`
	Director  string   `xml:"director,omitempty"`
	Credits   string   `xml:"credits,omitempty"`
	ID        nfoID    `xml:"uniqueid"`
}

type nfoID struct {
	Type    string `xml:"type,attr"`
	Default bool   `xml:"default,attr"`
	Value   string `xml:",chardata"`
}

// nfo is r's metadata as a movie.nfo. Its labels are written both as
// genres, which Plex shows and filters by, and as tags, which Kodi does.
// The format has nowhere for a location but the end of the plot.
func nfo(r *config.Resolved) ([]byte, error) {
	m := r.Metadata
	labels, plot := m.Labels(), m.Plot
	if at := m.Location(); at != "" {
		plot = strings.TrimLeft(strings.TrimSpace(plot)+"\n\n"+at, "\n")
	}
	b, err := xml.MarshalIndent(movieNFO{
		Title: m.Title, SortTitle: r.Name, Tagline: m.Tagline, Plot: plot,
		Premiered: string(m.Date), Year: m.Year(), Genres: labels, Tags: labels, Country: m.Country,
		Director: m.Director, Credits: m.Credits,
		ID: nfoID{Type: "videoencoder", Default: true, Value: filepath.Base(r.Dir) + "-" + r.Name},
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("writing movie.nfo: %w", err)
	}
	return append([]byte(xml.Header), append(b, '\n')...), nil
}

// warnHDRSmaller warns if any of r's HDR files has no higher a bitrate
// than an SDR one, since Plex plays the version with the highest by
// default.
func warnHDRSmaller(r *config.Resolved, vds []probe.VideoData, placed []placement) {
	if !r.Library.Enabled() {
		return
	}
	var sdr, hdr float64 // the highest SDR and lowest HDR bitrates
	for _, p := range placed {
		fi, err := os.Stat(p.j.Result())
		if err != nil || vds[p.source].Duration <= 0 {
			return
		}
		rate := float64(fi.Size()) * 8 / vds[p.source].Duration.Seconds()
		if p.tone != probe.HDR {
			sdr = max(sdr, rate)
		} else if hdr == 0 || rate < hdr {
			hdr = rate
		}
	}
	if sdr > 0 && hdr > 0 && hdr <= sdr {
		slog.Warn("The HDR file's bitrate isn't above the SDR one's, so a media server may play SDR by default; raise the rendition's hdr: quality",
			"video", r.Name, "hdr_mbps", fmt.Sprintf("%.1f", hdr/1e6), "sdr_mbps", fmt.Sprintf("%.1f", sdr/1e6))
	}
}
