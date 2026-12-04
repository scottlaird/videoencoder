package worker

import (
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

func TestDeviceFailure(t *testing.T) {
	for _, tt := range []struct {
		stderr string
		want   bool
	}{
		{"[hevc_qsv @ 0x6000] Error initializing an internal MFX session: unsupported (-3)", true},
		{"[h264_nvenc @ 0x1] OpenEncodeSessionEx failed: out of memory (10): (no details)", true},
		{"[AVHWDeviceContext @ 0x2] Failed to initialise VAAPI connection: -1 (unknown libva error).", true},
		{"[hevc_qsv @ 0x1] Failed to set value 'veryslow' for option 'preset': Invalid argument", false},
		{"Unrecognized option 'frobnicate'.", false},
		{"No such file or directory", false},
	} {
		if got := deviceFailure(tt.stderr); got != tt.want {
			t.Errorf("deviceFailure(%q) = %v, want %v", tt.stderr, got, tt.want)
		}
	}
}

func TestQuarantine(t *testing.T) {
	a := api.Device{Kind: "qsv", Path: "/dev/dri/renderD128", Sessions: 2}
	b := api.Device{Kind: "qsv", Path: "/dev/dri/renderD129", Sessions: 3}
	w := &Worker{Caps: api.Caps{Encoders: []string{"hevc_qsv"}, Devices: []api.Device{a, b}, Budget: api.Resources{Threads: 8, MemoryGB: 8}},
		QuarantineFor: 50 * time.Millisecond}
	free, _, q := w.free()
	if free.Sessions["qsv"] != 3 || len(q) != 0 {
		t.Fatalf("before: free %v, quarantined %v", free.Sessions, q)
	}
	w.mu.Lock()
	w.quarantineLocked(b)
	picked := w.pickDevicesLocked(api.Lease{Task: api.Task{Needs: api.Needs{Resources: api.Resources{Sessions: map[string]int{"qsv": 1}}}}})
	w.mu.Unlock()
	if picked["qsv"].Path != a.Path {
		t.Errorf("picked %v with %s out of use, want %s", picked, b.Path, a.Path)
	}
	free, _, q = w.free()
	if free.Sessions["qsv"] != 2 || len(q) != 1 || q[0].Path != b.Path {
		t.Errorf("quarantined: free %v, quarantined %v", free.Sessions, q)
	}
	time.Sleep(60 * time.Millisecond)
	if free, _, q = w.free(); free.Sessions["qsv"] != 3 || len(q) != 0 {
		t.Errorf("after the quarantine: free %v, quarantined %v", free.Sessions, q)
	}
}

func TestApplyRecheck(t *testing.T) {
	w := &Worker{Caps: api.Caps{Encoders: []string{"libx264"}}, rehello: make(chan struct{}, 1)}
	w.applyRecheck([]string{"libx264"}, []api.Device{})
	select {
	case <-w.rehello:
		t.Error("an unchanged recheck asked for a hello")
	default:
	}
	w.applyRecheck([]string{"hevc_qsv", "libx264"}, []api.Device{{Kind: "qsv", Sessions: 2}})
	select {
	case <-w.rehello:
	default:
		t.Error("a changed recheck didn't ask for a hello")
	}
	if c := w.caps(); len(c.Encoders) != 2 || c.Budget.Sessions["qsv"] != 2 {
		t.Errorf("caps after recheck = %+v", c)
	}
}
