package master

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/ffmpeg"
)

// A pinned task runs only on its class of device: on a worker that has
// it, and on that worker's device of that class.
func TestPinnedTask(t *testing.T) {
	c := newTestCluster(t)
	media := c.media()
	var devs atomicDevices
	exec := func(name string) func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
		return func(ctx context.Context, argv []string, total time.Duration, progress func(ffmpeg.Progress), stderr io.Writer) error {
			devs.add(name + " " + argv[slices.Index(argv, "-qsv_device")+1])
			return writeOutputs(argv)
		}
	}
	a310 := api.Device{Kind: "qsv", Path: "/dev/dri/renderD128", Model: "A310", Sessions: 4}
	b580 := api.Device{Kind: "qsv", Path: "/dev/dri/renderD129", Model: "B580", Sessions: 2}
	c.startWorker("old", exec("old"), 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"hevc_qsv"}, Devices: []api.Device{a310}}))
	c.startWorker("new", exec("new"), 20*time.Millisecond, withCaps(api.Caps{Encoders: []string{"hevc_qsv"}, Devices: []api.Device{a310, b580}}))

	if got := c.m.DeviceClasses("hevc_qsv"); !slices.Equal(got, []string{"qsv/A310", "qsv/B580"}) {
		t.Errorf("DeviceClasses(hevc_qsv) = %v, want A310 (8 sessions) before B580 (2)", got)
	}
	if got := c.m.DeviceClasses("libx265"); got != nil {
		t.Errorf("DeviceClasses(libx265) = %v", got)
	}

	r := &Runner{M: c.m, Tag: "m"}
	for i := range 3 {
		argv := encodeCommand(t, media, "p"+string(rune('a'+i)), "hevc_qsv", "-qsv_device", "{device}")
		if err := r.Run(ffmpeg.WithPin(context.Background(), "qsv/B580"), argv); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range devs.list() {
		if d != "new /dev/dri/renderD129" {
			t.Errorf("a task pinned to qsv/B580 ran on %s", d)
		}
	}
	// A pin for a kind of device the task doesn't use is ignored.
	if err := r.Run(ffmpeg.WithPin(context.Background(), "nvenc/4090"), encodeCommand(t, media, "q", "hevc_qsv", "-qsv_device", "{device}")); err != nil {
		t.Fatal(err)
	}
}

func TestNeedsAllows(t *testing.T) {
	a310 := api.Device{Kind: "qsv", Model: "A310"}
	plain := api.Device{Kind: "qsv"}
	nv := api.Device{Kind: "nvenc", Model: "4090"}
	for _, tc := range []struct {
		pin  string
		d    api.Device
		want bool
	}{
		{"", a310, true},
		{"qsv/A310", a310, true},
		{"qsv/B580", a310, false},
		{"qsv/A310", plain, false},
		{"qsv", plain, true},
		{"qsv/A310", nv, true}, // another kind: not its business
	} {
		if got := (api.Needs{Pin: tc.pin}).Allows(tc.d); got != tc.want {
			t.Errorf("pin %q allows %s = %v, want %v", tc.pin, tc.d.Class(), got, tc.want)
		}
	}
}
