package progress

import (
	"strings"
	"testing"
	"time"
)

func TestArrange(t *testing.T) {
	running := func(name, batch, text string, left time.Duration) Task {
		return Task{Name: name, Status: Running, Batch: batch, State: State{Text: text, Remaining: left}}
	}
	waiting := func(name, batch, why string) Task {
		return Task{Name: name, Status: Running, Batch: batch, Detail: why, State: State{Text: "waiting for a worker", Waiting: true}}
	}
	tasks := []Task{
		{Name: "audio", Status: Done, Detail: "done"},
		running("hdr/av1-480", "hdr/av1-480", "on render2 · 45%", 10*time.Minute),
		running("hdr/av1-720", "hdr/av1-480", "on render2 · 45%", 10*time.Minute),
		running("hdr/av1-4320", "hdr/av1-4320", "on scottdesk · 36%", time.Hour),
		{Name: "thumbs", Status: Running, Batch: "thumbs", Detail: "new"}, // no report yet
		waiting("sdr/av1-480", "sdr/av1-480", "settings changed"),
		waiting("sdr/av1-720", "sdr/av1-480", "new"),
		{Name: "sdr/h264-480", Status: Queued, Batch: "sdr/h264-480", Detail: "new"},
		{Name: "package", Status: Queued},
	}
	var got []string
	for _, g := range Arrange(tasks) {
		if g.Batch {
			got = append(got, g.Heading()+" | "+g.Names())
		} else {
			got = append(got, g.Names()+" "+g.Tasks[0].Detail)
		}
	}
	want := []string{
		"running on scottdesk · 36% | hdr/av1-4320",
		"running on render2 · 45% | hdr/av1-480, hdr/av1-720",
		"running · new | thumbs",
		"waiting for a worker · settings changed, new | sdr/av1-480, sdr/av1-720",
		"queued · new | sdr/h264-480",
		"package ",
		"audio done",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("Arrange() =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
