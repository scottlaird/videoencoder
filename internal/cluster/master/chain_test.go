package master

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/worker"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
)

var logPathRE = regexp.MustCompile(`log_path=([^:]+)`)

// chainFFmpeg is a fake ffmpeg for chains: it writes 5 bytes to each
// output in scratch, and a log to each libvmaf log_path.
func chainFFmpeg(scratch string, mu *sync.Mutex, ran *[][]string) worker.ExecFunc {
	return func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		mu.Lock()
		*ran = append(*ran, argv)
		mu.Unlock()
		for _, a := range argv {
			if strings.HasPrefix(a, scratch) && strings.HasSuffix(a, ".mp4") && a != argv[slices.Index(argv, "-i")+1] {
				if err := os.WriteFile(a, []byte("12345"), 0o644); err != nil {
					return err
				}
			}
			for _, m := range logPathRE.FindAllStringSubmatch(a, -1) {
				if err := os.WriteFile(m[1], []byte(`{"vmaf": 95}`), 0o644); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

// A chain runs as one task, on a worker with libvmaf: its scratch
// directory on the worker's own disk, its output moved into place, and
// its scratch file's size reported.
func TestRunChain(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	src, ref := filepath.Join(media, "src.mov"), filepath.Join(media, "ref.mkv")
	for _, p := range []string{src, ref} {
		os.WriteFile(p, []byte("video"), 0o644)
	}
	var mu sync.Mutex
	var ranNoVMAF, ran [][]string
	c.startWorker("novmaf", chainFFmpeg("/nowhere", &mu, &ranNoVMAF), 20*time.Millisecond,
		withCaps(api.Caps{Encoders: []string{"libx264"}}))
	workerScratch := t.TempDir()
	c.startWorker("render1", chainFFmpeg(workerScratch, &mu, &ran), 20*time.Millisecond,
		withCaps(api.Caps{Encoders: []string{"libx264", api.VMAF}}),
		func(w *worker.Worker) { w.ScratchDir = workerScratch })

	scratch := filepath.Join(media, "scratch-t")
	trial := filepath.Join(scratch, "t.mp4")
	log := filepath.Join(media, "t.vmaf.json")
	r := &Runner{M: c.m}
	sizes, err := r.RunChain(context.Background(), &ffmpeg.Chain{
		Label: "tune trial t",
		Cmds: [][]string{
			{"ffmpeg", "-i", src, "-c:v", "libx264", "-crf", "24", trial},
			{"ffmpeg", "-i", trial, "-i", ref, "-filter_complex", "[0:v][1:v]libvmaf=log_path=" + log + ":n_threads=4", "-f", "null", "-"},
		},
		Scratch: scratch,
		Outputs: []string{log},
		Sizes:   []string{trial},
	})
	if err != nil {
		t.Fatalf("RunChain() = %v; ran %q", err, ran)
	}
	if !slices.Equal(sizes, []int64{5}) {
		t.Errorf("sizes = %v, want [5]", sizes)
	}
	if data, err := os.ReadFile(log); err != nil || string(data) != `{"vmaf": 95}` {
		t.Errorf("log = %q, %v", data, err)
	}
	if len(ranNoVMAF) != 0 {
		t.Errorf("a worker without libvmaf ran %q", ranNoVMAF)
	}
	if len(ran) != 2 {
		t.Fatalf("render1 ran %d commands, want 2: %q", len(ran), ran)
	}
	if out := ran[0][len(ran[0])-1]; !strings.HasPrefix(out, workerScratch+"/videoencoder-") {
		t.Errorf("the trial went to %s, not the worker's scratch directory", out)
	}
	if left, _ := os.ReadDir(workerScratch); len(left) != 0 {
		t.Errorf("the worker's scratch directory still holds %v", left)
	}
	if left, _ := filepath.Glob(filepath.Join(media, "*partial*")); len(left) != 0 {
		t.Errorf("partials left behind: %v", left)
	}
	if _, err := os.Stat(scratch); err == nil {
		t.Errorf("the chain's scratch directory was made on the master")
	}
}
