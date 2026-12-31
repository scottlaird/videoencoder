// Package api is the wire format between the master, its workers and
// clients: JSON over HTTPS with mutual TLS. Paths under /v1/worker/
// need a worker certificate; the others need a client's, except
// /v1/renew, which any member may call for itself.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// ProtocolHeader carries the protocol version on every request and
// reply; a mismatch is refused with 426.
const (
	ProtocolHeader = "Videoencoder-Protocol"
	Protocol       = "1"
)

// Paths.
const (
	PathHello   = "/v1/worker/hello"
	PathLease   = "/v1/worker/lease"
	PathRenew   = "/v1/renew"
	PathWorkers = "/v1/workers"
	// PathTasks + "{lease}/bounce" bounces one task.
	PathTasks = "/v1/tasks/"
)

// Worker states.
const (
	WorkerReady    = "ready"
	WorkerPaused   = "paused"   // takes no new work until resumed
	WorkerDraining = "draining" // finishing its tasks, taking no more
	WorkerDrained  = "drained"  // drained and idle: safe to restart
	WorkerStalled  = "stalled"  // takes no new work while a task of its is stalled
)

// CostRequest changes a worker's cost, at PathWorkers/{name}/cost.
type CostRequest struct {
	Cost float64 `json:"cost"`
	// Save keeps it after the worker next restarts, and across master
	// restarts.
	Save bool `json:"save"`
}

// BounceReply lists the leases bounced.
type BounceReply struct {
	Bounced []string `json:"bounced"`
}

// LeasePoll is how long the master holds a lease request open before
// answering 204 when it has nothing to hand out.
const LeasePoll = 30 * time.Second

// Error is the body of every error reply.
type Error struct {
	Status     int    `json:"-"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	RetryAfter int    `json:"retry_after,omitempty"` // seconds
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s (%d %s)", e.Message, e.Status, e.Code)
}

// Retryable reports whether a request that failed with err may be
// tried again: network errors and 503s are, other HTTP errors aren't.
func Retryable(err error) bool {
	var e *Error
	if errors.As(err, &e) {
		return e.Status == http.StatusServiceUnavailable
	}
	return err != nil
}

// Hello is what a worker sends on every (re)connect.
type Hello struct {
	// Instance is random, and different each time the worker starts, so
	// the master can tell a restart from another hello by the same
	// process. Without one, every hello counts as a restart.
	Instance string            `json:"instance,omitempty"`
	Version  string            `json:"version"` // of videoencoder
	Facts    map[string]string `json:"facts"`   // os, arch, cpus, memory_gb, ffmpeg
	// Leases are the leases it is still running, or reporting the
	// result of, so a restarted master can adopt them.
	Leases []HeldLease `json:"leases"`
	// Cost is the cost factor from worker.yaml; 0 means 1.
	Cost float64 `json:"cost,omitempty"`
	// Roots are the logical roots the worker maps: the trees it can
	// reach, and so gets tasks for.
	Roots []string `json:"roots"`
	// Caps are the encoders, devices and budget it has.
	Caps Caps `json:"caps"`
}

// HeldLease is a lease a worker holds, as it tells the master in
// hello: enough for a master that has never heard of it to adopt it.
type HeldLease struct {
	ID    string `json:"id"`
	Key   string `json:"key"` // the task's key: what it does
	Label string `json:"label"`
	// Partials are what it writes, with the attempt already in them.
	Partials []string  `json:"partials"`
	Started  time.Time `json:"started"`
}

// HelloReply is the master's answer to Hello.
type HelloReply struct {
	Adopt []string `json:"adopt"` // leases to keep running
	Kill  []string `json:"kill"`  // leases to stop
	// Heartbeat is how often to heartbeat running leases, in seconds.
	Heartbeat int `json:"heartbeat"`
}

// LeaseRequest asks for work.
type LeaseRequest struct {
	// Free is what the worker has spare now.
	Free Resources `json:"free"`
	// Idle is set when it's running nothing, so it may take a task
	// bigger than its whole budget rather than leave it waiting
	// forever.
	Idle bool `json:"idle"`
	// Quarantined are devices it has taken out of use for a while
	// after they failed.
	Quarantined []Device `json:"quarantined,omitempty"`
}

// RenewRequest asks for a new certificate for the caller's key.
type RenewRequest struct {
	Request string `json:"request"` // PEM certificate request
}

// RenewReply carries the new certificate.
type RenewReply struct {
	Cert string `json:"cert"` // PEM
}

// Worker is one worker as clients and the status page see it.
type Worker struct {
	Name      string            `json:"name"`
	Version   string            `json:"version"`
	Facts     map[string]string `json:"facts"`
	Cost      float64           `json:"cost"`
	Connected bool              `json:"connected"`
	// LastSeen is when the worker last talked to the master.
	LastSeen time.Time `json:"last_seen"`
	// Since is when it last said hello.
	Since time.Time `json:"since"`
	State string    `json:"state"` // WorkerReady, WorkerPaused, ...
	Roots []string  `json:"roots"`
	Caps  Caps      `json:"caps"`
	// Tasks are what it's running, and how far each has got.
	Tasks    []Running `json:"tasks"`
	InUse    Resources `json:"in_use"`
	Finished int       `json:"finished"` // tasks completed since it said hello
	Failed   int       `json:"failed"`
	// Speeds are how fast it is by encoder family, relative to a
	// typical 16-thread worker: 2 is twice as fast. Learned from the
	// tasks it finishes, or estimated from its budget until then.
	Speeds map[string]float64 `json:"speeds,omitempty"`
	// Quarantined are devices it has taken out of use after failures.
	Quarantined []Device `json:"quarantined,omitempty"`
}

// Running is a leased task, as clients and the status page see it.
type Running struct {
	Lease    string    `json:"lease"`
	Label    string    `json:"label"`
	Worker   string    `json:"worker"`
	Started  time.Time `json:"started"`
	Progress Heartbeat `json:"progress"`
}

// WriteError writes e as the reply.
func WriteError(w http.ResponseWriter, e *Error) {
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprint(e.RetryAfter))
	}
	WriteJSON(w, e.Status, e)
}

// WriteJSON writes v as the reply with status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(ProtocolHeader, Protocol)
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// Errorf makes an *Error.
func Errorf(status int, code, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}
