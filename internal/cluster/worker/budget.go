package worker

import (
	"log/slog"
	"runtime"
	"slices"
	"strconv"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/enroll"
)

// FilledCaps is Caps with its budget's defaults filled in: CPU threads
// and memory default to this host's, less a little for everything
// else, and device sessions are the devices' total.
func (w *Worker) FilledCaps() api.Caps { return w.caps() }

func (w *Worker) caps() api.Caps {
	w.capsMu.Lock()
	defer w.capsMu.Unlock()
	if w.capsFilled == nil {
		c := w.fillCaps()
		w.capsFilled = &c
	}
	return *w.capsFilled
}

// setCaps replaces the worker's encoders and devices, keeping its
// budget's threads and memory.
func (w *Worker) setCaps(encoders []string, devices []api.Device) {
	w.capsMu.Lock()
	defer w.capsMu.Unlock()
	w.Caps.Encoders, w.Caps.Devices = encoders, devices
	w.capsFilled = nil
}

func (w *Worker) fillCaps() api.Caps {
	c := w.Caps
	if c.Budget.Threads <= 0 {
		c.Budget.Threads = float64(runtime.NumCPU())
	}
	if c.Budget.MemoryGB <= 0 {
		gb, _ := strconv.ParseFloat(enroll.Facts()["memory_gb"], 64)
		if gb <= 0 {
			gb = 8
		}
		c.Budget.MemoryGB = gb * 0.8
	}
	c.Budget.Sessions = map[string]int{}
	for _, d := range c.Devices {
		c.Budget.Sessions[d.Kind] += d.Sessions
	}
	if c.Encoders == nil {
		c.Encoders = []string{}
	}
	if c.Devices == nil {
		c.Devices = []api.Device{}
	}
	return c
}

// sameDevice reports whether a and b are the same device.
func sameDevice(a, b api.Device) bool { return a.Kind == b.Kind && a.Path == b.Path }

// sessionsUsedLocked is how many sessions running tasks hold on each
// of c's devices. The caller holds w.mu.
func (w *Worker) sessionsUsedLocked(c api.Caps) []int {
	used := make([]int, len(c.Devices))
	for _, h := range w.held {
		for kind, d := range h.devices {
			if i := slices.IndexFunc(c.Devices, func(x api.Device) bool { return sameDevice(x, d) }); i >= 0 {
				used[i] += h.lease.Task.Needs.Resources.Sessions[kind]
			}
		}
	}
	return used
}

// free is what the worker has spare: its budget less what its running
// tasks reserved. A task's device sessions must come from one device,
// so a kind's free sessions are the most any one usable device of it
// has. idle is set when nothing is running. quarantined are the
// devices out of use.
func (w *Worker) free() (free api.Resources, idle bool, quarantined []api.Device) {
	c := w.caps()
	w.mu.Lock()
	defer w.mu.Unlock()
	free = api.Resources{Threads: c.Budget.Threads, MemoryGB: c.Budget.MemoryGB, Sessions: map[string]int{}}
	for _, h := range w.held {
		free.Threads -= h.lease.Task.Needs.Resources.Threads
		free.MemoryGB -= h.lease.Task.Needs.Resources.MemoryGB
	}
	used := w.sessionsUsedLocked(c)
	for i, d := range c.Devices {
		if w.quarantinedLocked(d) {
			quarantined = append(quarantined, d)
			continue
		}
		free.Sessions[d.Kind] = max(free.Sessions[d.Kind], d.Sessions-used[i])
	}
	return free, len(w.held) == 0, quarantined
}

// pickDevicesLocked chooses, for each kind of device l needs, the
// usable device of that kind with the most free sessions. A kind with
// none usable is left out. The caller holds w.mu.
func (w *Worker) pickDevicesLocked(l api.Lease) map[string]api.Device {
	c := w.caps()
	used := w.sessionsUsedLocked(c)
	out := map[string]api.Device{}
	for kind := range l.Task.Needs.Resources.Sessions {
		best := -1
		for i, d := range c.Devices {
			if d.Kind != kind || !l.Task.Needs.Allows(d) || w.quarantinedLocked(d) {
				continue
			}
			if best < 0 || d.Sessions-used[i] > c.Devices[best].Sessions-used[best] {
				best = i
			}
		}
		if best >= 0 {
			out[kind] = c.Devices[best]
		}
	}
	return out
}

// DeviceQuarantine is how long a device that failed stays out of use.
const DeviceQuarantine = 30 * time.Minute

// quarantineLocked takes d out of use for w.QuarantineFor. The caller
// holds w.mu.
func (w *Worker) quarantineLocked(d api.Device) {
	if w.quarantine == nil {
		w.quarantine = map[api.Device]time.Time{}
	}
	d = api.Device{Kind: d.Kind, Path: d.Path}
	until := time.Now().Add(w.quarantineFor())
	w.quarantine[d] = until
	slog.Warn("A hardware encoder failed; taking its device out of use", "kind", d.Kind, "device", d.Path, "until", until.Format(time.Kitchen))
}

// quarantinedLocked reports whether d is out of use. The caller holds
// w.mu.
func (w *Worker) quarantinedLocked(d api.Device) bool {
	k := api.Device{Kind: d.Kind, Path: d.Path}
	until, ok := w.quarantine[k]
	if ok && time.Now().After(until) {
		delete(w.quarantine, k)
		slog.Info("Putting a device back in use", "kind", d.Kind, "device", d.Path)
		return false
	}
	return ok
}

func (w *Worker) quarantineFor() time.Duration {
	if w.QuarantineFor > 0 {
		return w.QuarantineFor
	}
	return DeviceQuarantine
}

// changedChan is closed the next time a lease starts or ends.
func (w *Worker) changedChan() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.changed
}

// changedLocked wakes whoever waits on changedChan.
func (w *Worker) changedLocked() {
	close(w.changed)
	w.changed = make(chan struct{})
}
