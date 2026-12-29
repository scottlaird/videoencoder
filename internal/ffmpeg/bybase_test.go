package ffmpeg

import (
	"slices"
	"testing"
)

func TestByBase(t *testing.T) {
	soft, hard := []string{"ffmpeg", "-i", "in"}, []string{"ffmpeg", "-hwaccel", "qsv", "-i", "in"}
	a, b, c := &Job{Output: "a", Base: soft}, &Job{Output: "b", Base: hard}, &Job{Output: "c", Base: slices.Clone(soft)}
	got := (&Batch{Jobs: []*Job{a, b, c}}).ByBase()
	want := [][]*Job{{a, c}, {b}}
	if len(got) != len(want) {
		t.Fatalf("ByBase() made %d batches, want %d", len(got), len(want))
	}
	for i := range want {
		if !slices.Equal(got[i].Jobs, want[i]) {
			t.Errorf("batch %d = %v, want %v", i, got[i].Jobs, want[i])
		}
		if _, err := got[i].Argv(); err != nil {
			t.Errorf("batch %d: Argv() = %v, want nil", i, err)
		}
	}
	same := &Batch{Jobs: []*Job{a, c}}
	if got := same.ByBase(); len(got) != 1 || got[0] != same {
		t.Errorf("ByBase() of jobs with one base = %v, want the batch itself", got)
	}
	if got := (&Batch{}).ByBase(); len(got) != 0 {
		t.Errorf("ByBase() of an empty batch = %v, want none", got)
	}
}
