package worker

import (
	"runtime"
	"strconv"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/enroll"
)

// caps are the worker's capabilities, with its budget filled in: CPU
// threads and memory default to this host's, less a little for
// everything else, and device sessions are the devices' total.
// FilledCaps is Caps with its budget's defaults filled in.
func (w *Worker) FilledCaps() api.Caps { return w.caps() }

func (w *Worker) caps() api.Caps {
	w.capsOnce.Do(func() { w.capsFilled = w.fillCaps() })
	return w.capsFilled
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

// free is what the worker has spare: its budget less what its running
// tasks reserved. A task's device sessions must come from one device,
// so a kind's free sessions are the most any one device of it has.
// idle is set when nothing is running.
func (w *Worker) free() (free api.Resources, idle bool) {
	c := w.caps()
	w.mu.Lock()
	defer w.mu.Unlock()
	free = api.Resources{Threads: c.Budget.Threads, MemoryGB: c.Budget.MemoryGB, Sessions: map[string]int{}}
	used := make([]int, len(c.Devices))
	for _, h := range w.held {
		free.Threads -= h.lease.Task.Needs.Resources.Threads
		free.MemoryGB -= h.lease.Task.Needs.Resources.MemoryGB
		for kind, i := range h.devices {
			used[i] += h.lease.Task.Needs.Resources.Sessions[kind]
		}
	}
	for i, d := range c.Devices {
		free.Sessions[d.Kind] = max(free.Sessions[d.Kind], d.Sessions-used[i])
	}
	return free, len(w.held) == 0
}

// pickDevices chooses, for each kind of device l needs, the device of
// that kind with the most free sessions. The caller holds w.mu.
func (w *Worker) pickDevicesLocked(l api.Lease) map[string]int {
	c := w.caps()
	used := make([]int, len(c.Devices))
	for _, h := range w.held {
		for kind, i := range h.devices {
			used[i] += h.lease.Task.Needs.Resources.Sessions[kind]
		}
	}
	out := map[string]int{}
	for kind := range l.Task.Needs.Resources.Sessions {
		best := -1
		for i, d := range c.Devices {
			if d.Kind == kind && (best < 0 || d.Sessions-used[i] > c.Devices[best].Sessions-used[best]) {
				best = i
			}
		}
		if best >= 0 {
			out[kind] = best
		}
	}
	return out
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
