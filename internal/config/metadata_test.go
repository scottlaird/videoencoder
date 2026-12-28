package config

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestMetadataFromName(t *testing.T) {
	for _, tc := range []struct{ name, title, date string }{
		{"20261221-canyon1", "Canyon 1", "2026-12-21"},
		{"20260101-diablo1-fast2", "Diablo 1 Fast 2", "2026-01-01"},
		{"frogs", "Frogs", ""},
		{"20261341-notadate", "20261341 Notadate", ""},
		{"20261221", "20261221", ""},
		{"élan_vital", "Élan Vital", ""},
	} {
		var m Metadata
		m.fillFrom(tc.name)
		if m.Title != tc.title || string(m.Date) != tc.date {
			t.Errorf("fillFrom(%q) = %q, %q; want %q, %q", tc.name, m.Title, m.Date, tc.title, tc.date)
		}
	}
}

const libraryProject = `
source_dir: ../src
output: files
library: {nfo: true, artwork: true}
encoders:
  h264: null
  h265: null
  av1: null
  uhd: {codec: libx265, quality_flag: -crf, quality: 20}
renditions:
  uhd: {encoder: uhd, height: 2160, file: "{name_year}/{name_year} - {tone}.mp4"}
metadata: {director: Someone, tags: [default]}
`

func TestMetadataLayers(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	writeSources(t, src, "20261221-canyon1.mov", "frogs.mov")
	write(t, filepath.Join(src, MetadataFile), `
20261221-canyon1: {tags: [snow, canyon], plot: A canyon.}
frogs: {date: 2025-06-01, title: "Frogs!"}
gone: {title: Gone}
`)
	enc := filepath.Join(root, "enc")
	write(t, filepath.Join(enc, ProjectFile), libraryProject)
	if _, err := Discover(enc); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	for _, tc := range []struct {
		name, file string
		want       Metadata
	}{
		{"20261221-canyon1", "20261221-canyon1 (2026)/20261221-canyon1 (2026) - {tone}.mp4",
			Metadata{Title: "Canyon 1", Date: "2026-12-21", Plot: "A canyon.", Tags: []string{"snow", "canyon"}, Director: "Someone"}},
		{"frogs", "frogs (2025)/frogs (2025) - {tone}.mp4",
			Metadata{Title: "Frogs!", Date: "2025-06-01", Tags: []string{"default"}, Director: "Someone"}},
	} {
		r, err := (&Loader{}).Load(Video{Name: tc.name, Dir: enc})
		if err != nil {
			t.Fatalf("Load(%s): %v", tc.name, err)
		}
		if !reflect.DeepEqual(r.Metadata, tc.want) {
			t.Errorf("%s metadata = %+v, want %+v", tc.name, r.Metadata, tc.want)
		}
		if got := r.Renditions["uhd"].File; got != tc.file {
			t.Errorf("%s file = %q, want %q", tc.name, got, tc.file)
		}
	}
}

func TestMetadataErrors(t *testing.T) {
	for _, tc := range []struct{ name, project, metadata, want string }{
		{"unknown field", libraryProject, "a: {titel: x}", "titel"},
		{"bad season", libraryProject, "a: {season: autumn}", "winter, spring, summer, fall"},
		{"bad date", libraryProject, "a: {date: June}", "metadata.date"},
		{"shared folder", strings.Replace(libraryProject, "{name_year}/", "", 1), "", "its own folder"},
		{"stream", "source_dir: ../src\nlibrary: {nfo: true}\n", "", "library is only for output: files"},
	} {
		root := t.TempDir()
		writeSources(t, filepath.Join(root, "src"), "a.mov")
		write(t, filepath.Join(root, "src", MetadataFile), tc.metadata)
		write(t, filepath.Join(root, "enc", ProjectFile), tc.project)
		_, err := (&Loader{}).Load(Video{Name: "a", Dir: filepath.Join(root, "enc")})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Load() = %v, want an error with %q", tc.name, err, tc.want)
		}
	}
}

func TestMetadataLabels(t *testing.T) {
	for _, tc := range []struct {
		m        Metadata
		labels   []string
		location string
	}{
		{Metadata{}, nil, ""},
		{Metadata{Tags: []string{"river"}}, []string{"river"}, ""},
		{Metadata{Tags: []string{"river", "Washington"}, Country: "US", State: "Washington", County: "Whatcom", Place: "Picture Lake", Season: "fall"},
			[]string{"river", "Washington", "Fall", "Whatcom County"}, "Picture Lake, Whatcom County, Washington, US"},
		{Metadata{Country: "Canada", County: "Peace River County"}, []string{"Peace River County"}, "Peace River County, Canada"},
	} {
		if got := tc.m.Labels(); !slices.Equal(got, tc.labels) {
			t.Errorf("%+v Labels() = %q, want %q", tc.m, got, tc.labels)
		}
		if got := tc.m.Location(); got != tc.location {
			t.Errorf("%+v Location() = %q, want %q", tc.m, got, tc.location)
		}
	}
}
