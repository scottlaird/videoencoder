package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"
)

// MetadataFile, in a source_dir, describes its videos: a mapping from
// each video's name to its Metadata. It's optional, as is each entry.
const MetadataFile = "metadata.yaml"

// Metadata describes a video for people. None of it affects encodes, so
// changing it never causes one.
type Metadata struct {
	Title string `yaml:"title"` // unset, made from the video's name
	// Date is when it was made, as YYYY-MM-DD. Unset, it's taken from a
	// name that starts with YYYYMMDD.
	Date    Date     `yaml:"date"`
	Tagline string   `yaml:"tagline"`
	Plot    string   `yaml:"plot"`
	Tags    []string `yaml:"tags"`
	// Where and when it was made, from the largest area to the smallest.
	// County is without the word: Whatcom. Place is as people would say
	// it, such as "Picture Lake, Mount Shuksan".
	Country string `yaml:"country"`
	State   string `yaml:"state"` // or province
	County  string `yaml:"county"`
	Place   string `yaml:"place"`
	Season  string `yaml:"season"` // one of seasons

	Director string `yaml:"director"`
	Credits  string `yaml:"credits"`
}

// Date is a date as YYYY-MM-DD, or "".
type Date string

// UnmarshalYAML takes a date with or without quotes; YAML has its own
// type for one without.
func (d *Date) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: a date must be like 2026-12-21", n.Line)
	}
	if !isNull(n) {
		*d = Date(n.Value)
	}
	return nil
}

// Library says what to put beside a files output's files for media
// servers, such as Plex, that show each folder as one item.
type Library struct {
	// NFO writes the metadata to movie.nfo.
	NFO bool `yaml:"nfo"`
	// Artwork writes poster.jpg and background.jpg, and a copy of the
	// poster named for each file. They're SDR frames from
	// poster.offset; without them, a server may take its own from an
	// HDR file and show it washed out.
	Artwork bool `yaml:"artwork"`
}

// Enabled reports whether l adds anything.
func (l Library) Enabled() bool { return l.NFO || l.Artwork }

// Year is m's four-digit year, or "" without a date.
func (m Metadata) Year() string {
	year, _, _ := strings.Cut(string(m.Date), "-")
	return year
}

var seasons = []string{"winter", "spring", "summer", "fall"}

// Labels is m's tags, then its season, county and state in a form that
// makes sense without saying which is which: Fall, Whatcom County. It's
// for programs that only have a flat list of tags.
func (m Metadata) Labels() []string {
	labels := slices.Clone(m.Tags)
	season := m.Season
	if season != "" {
		season = strings.ToUpper(season[:1]) + season[1:]
	}
	for _, l := range []string{season, m.countyName(), m.State} {
		if l != "" && !slices.Contains(labels, l) {
			labels = append(labels, l)
		}
	}
	return labels
}

// Location is where m's video was made, from the smallest area to the
// largest, or "" if none of it is known.
func (m Metadata) Location() string {
	parts := []string{m.Place, m.countyName(), m.State, m.Country}
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), ", ")
}

func (m Metadata) countyName() string {
	if m.County == "" || strings.HasSuffix(m.County, " County") {
		return m.County
	}
	return m.County + " County"
}

func (m Metadata) validate() error {
	if m.Season != "" && !slices.Contains(seasons, m.Season) {
		return fmt.Errorf("metadata.season: %q must be one of %s", m.Season, strings.Join(seasons, ", "))
	}
	if m.Date == "" {
		return nil
	}
	if _, err := time.Parse(time.DateOnly, string(m.Date)); err != nil {
		return fmt.Errorf("metadata.date: %q must be a date like 2026-12-21", m.Date)
	}
	return nil
}

// fillFrom sets m's title and date, if unset, from its video's name.
func (m *Metadata) fillFrom(name string) {
	date, rest := splitDate(name)
	if m.Date == "" {
		m.Date = Date(date)
	}
	if m.Title == "" {
		m.Title = titleFrom(rest)
	}
}

// splitDate splits "20261221-canyon1" into "2026-12-21" and "canyon1".
// A name with no date in front, or nothing after it, is all rest.
func splitDate(name string) (date, rest string) {
	d, rest, ok := strings.Cut(name, "-")
	if !ok || rest == "" {
		return "", name
	}
	t, err := time.Parse("20060102", d)
	if err != nil {
		return "", name
	}
	return t.Format(time.DateOnly), rest
}

var wordThenNumber = regexp.MustCompile(`(\pL)(\d)`)

// titleFrom makes a title of a name: "diablo1-fast2" is "Diablo 1 Fast 2".
func titleFrom(name string) string {
	s := wordThenNumber.ReplaceAllString(strings.NewReplacer("-", " ", "_", " ").Replace(name), "$1 $2")
	words := strings.Fields(s)
	for i, w := range words {
		r := []rune(w)
		words[i] = strings.ToUpper(string(r[:1])) + string(r[1:])
	}
	return strings.Join(words, " ")
}

// checkLibrary checks that library's files, whose names are the same
// for every video, go in a folder of the video's own. It's called
// before the names in file: are filled in.
func (r *Resolved) checkLibrary() error {
	if !r.Library.Enabled() {
		return nil
	}
	if r.Output != OutputFiles {
		return fmt.Errorf("library is only for output: %s", OutputFiles)
	}
	for name, rd := range r.Renditions {
		if rd == nil {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(rd.File))
		if !strings.Contains(dir, "{name}") && !strings.Contains(dir, "{name_year}") {
			return fmt.Errorf("rendition %q: library needs each video in its own folder, as in file: %q", name, "{name}/{name}.mp4")
		}
	}
	return nil
}

// loadMetadata reads the metadata file of the source_dir dir: a mapping
// from video names, or nil if there is none.
func loadMetadata(dir string) (*yaml.Node, error) {
	path := filepath.Join(dir, MetadataFile)
	n, err := loadMapping(path)
	if err != nil || n == nil {
		return nil, err
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		var m Metadata
		if err := n.Content[i+1].Load(&m, yaml.WithKnownFields()); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", path, n.Content[i].Value, err)
		}
		if err := m.validate(); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", path, n.Content[i].Value, err)
		}
	}
	return n, nil
}

// metadataLayer returns the layer that the metadata file of the
// source_dir dir has for video name, or nil.
func metadataLayer(dir, name string) (*yaml.Node, error) {
	n, err := loadMetadata(dir)
	if err != nil || n == nil {
		return nil, err
	}
	e := mappingValue(n, name)
	if e == nil || isNull(e) {
		return nil, nil
	}
	key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "metadata"}
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{key, e}}, nil
}
