package worker

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

// deviceErrors are what ffmpeg says when a hardware encoder can't start
// or its device fails, as opposed to a bad command or input.
var deviceErrors = []string{
	// QSV
	"Error initializing an internal MFX session",
	"Error creating a MFX session",
	"Error initializing the MFX video core",
	"MFX session: unsupported",
	"Failed to create a VAAPI device",
	"Device creation failed",
	// NVENC and CUDA
	"OpenEncodeSessionEx failed",
	"No capable devices found",
	"No NVENC capable devices found",
	"CUDA_ERROR",
	"Cannot load libcuda",
	"cu->cuInit(0) failed",
	// VAAPI
	"Failed to initialise VAAPI connection",
	"vaInitialize failed",
	"No VA display found",
	// VideoToolbox
	"cannot create compression session",
	"Error: cannot create compression session",
	// AMF
	"AMF failed to initialise",
	"Failed to initialise AMF",
	// any
	"hardware device setup failed",
}

// deviceFailure reports whether stderr shows a hardware encoder or its
// device failing.
func deviceFailure(stderr string) bool {
	return slices.ContainsFunc(deviceErrors, func(s string) bool { return strings.Contains(stderr, s) })
}

// recheckLoop runs Recheck every RecheckEvery while the worker is idle,
// so a device that's been added, removed, or fixed is noticed without
// a restart. A busy worker tries again in 5 minutes, since a test
// encode on a device that's in use may fail for want of a session.
func (w *Worker) recheckLoop(ctx context.Context) {
	if w.Recheck == nil {
		return
	}
	every := w.RecheckEvery
	if every <= 0 {
		every = time.Hour
	}
	wait := every
	for {
		if api.Sleep(ctx, wait) != nil {
			return
		}
		wait = every
		w.mu.Lock()
		busy := len(w.held) > 0
		w.mu.Unlock()
		if busy {
			wait = min(every, 5*time.Minute)
			continue
		}
		encoders, devices, err := w.Recheck(ctx)
		if err != nil {
			slog.Warn("Couldn't check this worker's encoders again", "err", err)
			continue
		}
		w.applyRecheck(encoders, devices)
	}
}

// applyRecheck takes a recheck's encoders and devices, and tells the
// master if they changed. A task started meanwhile keeps its device.
func (w *Worker) applyRecheck(encoders []string, devices []api.Device) {
	c := w.caps()
	if slices.Equal(c.Encoders, encoders) && slices.EqualFunc(c.Devices, devices, func(a, b api.Device) bool { return a == b }) {
		return
	}
	slog.Info("This worker's encoders or devices changed; telling the master", "encoders", len(encoders), "devices", devices)
	w.setCaps(encoders, devices)
	w.askRehello()
}
