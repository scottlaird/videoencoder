package worker

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

const encodersOutput = `Encoders:
 V..... = Video
 A..... = Audio
 ------
 V....D libx264              libx264 H.264 / AVC (codec h264)
 V....D h264_nvenc           NVIDIA NVENC H.264 encoder (codec h264)
 V....D hevc_qsv             HEVC (Intel Quick Sync Video acceleration) (codec hevc)
 V....D av1_qsv              AV1 (Intel Quick Sync Video acceleration) (codec av1)
 V....D libsvtav1            SVT-AV1 (codec av1)
 A....D aac                  AAC (Advanced Audio Coding)
`

func TestDetect(t *testing.T) {
	var tested []string
	run := func(ctx context.Context, argv []string) ([]byte, error) {
		if slices.Contains(argv, "-encoders") {
			return []byte(encodersOutput), nil
		}
		if slices.Contains(argv, "-filters") {
			return []byte(" ... libvmaf           VV->V      Calculate the VMAF between two video streams.\n"), nil
		}
		enc := argv[slices.Index(argv, "-c:v")+1]
		tested = append(tested, enc)
		if enc == "h264_nvenc" {
			return []byte("No NVENC capable devices found"), errors.New("exit status 1")
		}
		return nil, nil
	}
	devices := []api.Device{
		{Kind: "qsv", Path: "/dev/dri/renderD129", Model: "A310"},
		{Kind: "nvenc", Path: "0"},
	}
	encs, devs, err := Detect(context.Background(), "ffmpeg", devices, run)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"aac", "av1_qsv", "hevc_qsv", "libsvtav1", "libx264", api.VMAF}; !slices.Equal(encs, want) {
		t.Errorf("encoders = %v, want %v", encs, want)
	}
	if want := []string{"av1_qsv", "h264_nvenc", "hevc_qsv"}; !slices.Equal(tested, want) {
		t.Errorf("test-encoded %v, want only the hardware ones: %v", tested, want)
	}
	// nvenc doesn't work, so its device is dropped; qsv keeps the listed
	// device, with the default session count.
	if len(devs) != 1 || devs[0].Path != "/dev/dri/renderD129" || devs[0].Sessions != 2 || devs[0].Model != "A310" {
		t.Errorf("devices = %+v", devs)
	}

	// With nothing listed, a working kind gets a default device.
	_, devs, _ = Detect(context.Background(), "ffmpeg", nil, run)
	if len(devs) != 1 || devs[0].Kind != "qsv" || devs[0].Path != "" {
		t.Errorf("devices with none listed = %+v", devs)
	}
}
