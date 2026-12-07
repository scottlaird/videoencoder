package api

import (
	"maps"
	"slices"
	"strings"
)

// Caps is what a worker can run, as it reports in hello.
type Caps struct {
	// Encoders are the ffmpeg encoders it has: software ones as ffmpeg
	// lists them, hardware ones only once a test encode works. VMAF is
	// listed too if its ffmpeg has the filter, which tune's scoring
	// needs.
	Encoders []string `json:"encoders"`
	// Devices are its hardware encoders' devices.
	Devices []Device `json:"devices"`
	// Budget is how much it may run at once.
	Budget Resources `json:"budget"`
}

// Device is one hardware encoding device.
type Device struct {
	Kind string `json:"kind" yaml:"kind"` // "qsv", "nvenc", "vaapi", "videotoolbox" or "amf"
	// Path is what a task's {device} placeholder becomes, such as
	// /dev/dri/renderD129; "" for the default device.
	Path string `json:"path,omitempty" yaml:"path"`
	// Model names it for people, and later for tuning: "A310".
	Model string `json:"model,omitempty" yaml:"model"`
	// Sessions is how many encodes it runs at once.
	Sessions int `json:"sessions" yaml:"sessions"`
}

// Class is the device's class, what a tuned quality is pinned to: its
// kind and model, such as "qsv/A310", or its kind alone without a
// model. Devices of one class encode alike.
func (d Device) Class() string {
	if d.Model == "" {
		return d.Kind
	}
	return d.Kind + "/" + d.Model
}

// ClassKind is the kind of device in class.
func ClassKind(class string) string {
	kind, _, _ := strings.Cut(class, "/")
	return kind
}

// Resources are amounts of CPU, memory and device sessions: a worker's
// budget, what it has free, or what a task needs.
type Resources struct {
	Threads  float64 `json:"threads"`
	MemoryGB float64 `json:"memory_gb"`
	// Sessions are device sessions by kind.
	Sessions map[string]int `json:"sessions,omitempty"`
}

// ThreadSlack is how far past its thread budget a busy worker may go,
// as a share of the budget. Too many threads only slows each task a
// little, and an encode's estimate is what it could use, not what it
// needs; memory and device sessions are counted strictly.
const ThreadSlack = 0.5

// Fits reports whether r fits within free.
func (r Resources) Fits(free Resources) bool {
	if r.Threads > free.Threads || r.MemoryGB > free.MemoryGB {
		return false
	}
	return r.SessionsFit(free)
}

// SessionsFit reports whether r's device sessions fit within free's.
func (r Resources) SessionsFit(free Resources) bool {
	for k, n := range r.Sessions {
		if n > free.Sessions[k] {
			return false
		}
	}
	return true
}

// Add returns r plus o.
func (r Resources) Add(o Resources) Resources {
	out := Resources{Threads: r.Threads + o.Threads, MemoryGB: r.MemoryGB + o.MemoryGB, Sessions: maps.Clone(r.Sessions)}
	if out.Sessions == nil {
		out.Sessions = map[string]int{}
	}
	for k, n := range o.Sessions {
		out.Sessions[k] += n
	}
	return out
}

// Sub returns r minus o.
func (r Resources) Sub(o Resources) Resources {
	neg := Resources{Threads: -o.Threads, MemoryGB: -o.MemoryGB, Sessions: map[string]int{}}
	for k, n := range o.Sessions {
		neg.Sessions[k] = -n
	}
	return r.Add(neg)
}

// DeviceKind is the kind of device a hardware encoder needs, from its
// name's suffix, or "" for a software encoder.
func DeviceKind(encoder string) string {
	for _, k := range []string{"qsv", "nvenc", "vaapi", "videotoolbox", "amf"} {
		if strings.HasSuffix(encoder, "_"+k) {
			return k
		}
	}
	return ""
}

// Needs is what a task needs from the worker that runs it.
type Needs struct {
	// Encoders it uses; the worker must have every one.
	Encoders []string `json:"encoders"`
	// Resources it's expected to use: an estimate, since nothing
	// enforces it.
	Resources Resources `json:"resources"`
	// Pin, if set, is the class of device its hardware encoder must
	// use (see Device.Class): the one its quality was tuned on.
	Pin string `json:"pin,omitempty"`
}

// CanRun reports whether a worker with caps has every encoder n uses
// and every kind of device, ignoring how busy it is.
func (n Needs) CanRun(caps Caps) bool {
	for _, e := range n.Encoders {
		if !slices.Contains(caps.Encoders, e) {
			return false
		}
	}
	for kind := range n.Resources.Sessions {
		if !slices.ContainsFunc(caps.Devices, func(d Device) bool { return d.Kind == kind && n.Allows(d) }) {
			return false
		}
	}
	return true
}

// Allows reports whether n's pin lets it use d.
func (n Needs) Allows(d Device) bool {
	return n.Pin == "" || ClassKind(n.Pin) != d.Kind || d.Class() == n.Pin
}

// VMAF is listed among a worker's encoders when its ffmpeg has the
// libvmaf filter.
const VMAF = "libvmaf"

// DevicePlaceholder in a task's arguments becomes the path of the
// device the worker gives the task.
const DevicePlaceholder = "{device}"
