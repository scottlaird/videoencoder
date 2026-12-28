package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/master"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
	"github.com/scottlaird/videoencoder/internal/probe"
	"github.com/scottlaird/videoencoder/internal/state"
)

// fixedSplit is a splitter that always gives the same batches, and
// keeps the stage it was asked about.
type fixedSplit struct {
	batches [][]int
	got     master.Stage
}

func (f *fixedSplit) Split(ctx context.Context, s master.Stage) [][]int {
	f.got = s
	return f.batches
}

func TestSplitBatch(t *testing.T) {
	m, _ := state.Load(t.TempDir(), "v")
	batch := &ffmpeg.Batch{Manifest: m}
	for _, h := range []int{480, 1080, 2160} {
		batch.Jobs = append(batch.Jobs, &ffmpeg.Job{Slot: fmt.Sprintf("main/av1-%d", h), Args: []string{"-vf", fmt.Sprintf("scale=-2:%d", h), "-c:v", "libsvtav1"}})
	}
	vd := probe.VideoData{Width: 3840, Height: 2160, FPS: 25, Duration: 10 * time.Second}

	// Locally, a batch is never split.
	if got := (deps{}).splitBatch(context.Background(), batch, vd); len(got) != 1 || got[0] != batch {
		t.Errorf("local splitBatch() = %v, want the batch itself", got)
	}

	f := &fixedSplit{batches: [][]int{{0, 1}, {2}}}
	got := deps{cluster: f}.splitBatch(context.Background(), batch, vd)
	if len(got) != 2 || len(got[0].Jobs) != 2 || got[1].Jobs[0] != batch.Jobs[2] {
		t.Fatalf("splitBatch() = %v", got)
	}
	for _, b := range got {
		if b.Manifest != m {
			t.Error("a split batch doesn't share the video's manifest")
		}
	}
	if f.got.Frames != 250 || f.got.Height != 2160 || len(f.got.Outputs) != 3 || f.got.Outputs[2][1] != "scale=-2:2160" {
		t.Errorf("stage = %+v", f.got)
	}
}

func TestRunAll(t *testing.T) {
	// In a cluster every piece starts before any finishes, and a
	// failure doesn't stop the others.
	var started atomic.Int32
	all := make(chan struct{})
	var once sync.Once
	var finished atomic.Int32
	work := make([]func() error, 3)
	for i := range work {
		work[i] = func() error {
			if started.Add(1) == 3 {
				once.Do(func() { close(all) })
			}
			select {
			case <-all:
			case <-time.After(5 * time.Second):
				return errors.New("ran one at a time")
			}
			finished.Add(1)
			if i == 0 {
				return errors.New("piece 0 failed")
			}
			return nil
		}
	}
	err := deps{cluster: &fixedSplit{}}.runAll(work)
	if err == nil || err.Error() != "piece 0 failed" || finished.Load() != 3 {
		t.Errorf("runAll() in a cluster = %v with %d finished, want piece 0's failure and 3", err, finished.Load())
	}

	// Locally they run in order, stopping at the first failure.
	var order []int
	local := []func() error{
		func() error { order = append(order, 0); return nil },
		func() error { order = append(order, 1); return errors.New("stop") },
		func() error { order = append(order, 2); return nil },
	}
	if err := (deps{}).runAll(local); err == nil || fmt.Sprint(order) != "[0 1]" {
		t.Errorf("local runAll() = %v after %v, want an error after [0 1]", err, order)
	}
}

// A video's batches record into one manifest at once without losing
// any entry.
func TestManifestConcurrentRecord(t *testing.T) {
	dir := t.TempDir()
	m, _ := state.Load(dir, "v")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			m.Record(fmt.Sprintf("main/s%d", i), state.Entry{Key: "k", Output: fmt.Sprintf("o%d", i)})
			if err := m.Save(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	back, err := state.Load(dir, "v")
	if err != nil || len(back.Entries) != 20 {
		t.Errorf("saved %d entries (%v), want 20", len(back.Entries), err)
	}
}

func TestEachVideo(t *testing.T) {
	its := make([]item, 6)
	for i := range its {
		its[i].video.Name = fmt.Sprint(i)
	}
	for _, atOnce := range []int{1, 3} {
		var mu sync.Mutex
		running, most := 0, 0
		all := make(chan struct{}) // closed when atOnce are running
		errs := eachVideo(context.Background(), its, atOnce, func(it item) error {
			mu.Lock()
			running++
			most = max(most, running)
			if running == atOnce {
				select {
				case <-all:
				default:
					close(all)
				}
			}
			mu.Unlock()
			select {
			case <-all:
			case <-time.After(5 * time.Second):
				return errors.New("not enough at once")
			}
			mu.Lock()
			running--
			mu.Unlock()
			if it.video.Name == "4" {
				return errors.New("four")
			}
			return nil
		})
		if most != atOnce {
			t.Errorf("%d videos ran at once, want %d", most, atOnce)
		}
		if err := errors.Join(errs...); err == nil || err.Error() != "four" || errs[4] == nil {
			t.Errorf("errors = %v, want only video 4's", errs)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	eachVideo(ctx, its, 1, func(item) error { n++; cancel(); return nil })
	if n != 1 {
		t.Errorf("%d videos ran, want none after the cancel", n)
	}
}
