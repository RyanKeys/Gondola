package main

import (
	"net/http"
	"sync"
	"time"
)

// The in-flight registry (status-indication spec Part C; SPEC
// section 15.6): the present tense the activity ring cannot give.
// Activity entries are history — what just happened; this registry
// is what is happening right now. The proxy adds an entry when a
// routed request starts, marks it generating at the response's
// first byte, and removes it when the request completes or the
// client disconnects. Nothing here feeds back into routing or
// estimation; section 29 reads the per-backend count only as a
// drain guard before unloading an exited backend. The section 30
// admission queue extends this registry rather than inventing a
// second one.

// In-flight states. A request is queued from the moment Gondola
// has committed to a backend until the first response byte comes
// back — wake waits, engine swaps, and backend-side queuing all
// live in that window, which is exactly the window that used to be
// invisible — and generating from the first byte to completion.
const (
	inflightQueued     = "queued"
	inflightGenerating = "generating"
)

// inflightEntry is one routed-but-unfinished request.
type inflightEntry struct {
	id        uint64
	Requested string // model as requested by the client
	Role      string // role the request routed as, when it routed as one
	Served    string // model the chosen backend will serve
	Backend   string
	Path      string
	Mode      string
	InTok     int // estimated prompt tokens (section 26 estimator)
	OutCap    int // requested output cap (section 26 estimator)

	state     string
	startedAt time.Time
	stateAt   time.Time // when the current state began

	// Section 30: the admission estimate (input + reserved
	// output) for backends with a declared budget, and the
	// request's 1-based position in that backend's admission
	// queue while it waits (0 once admitted or when the backend
	// has no budget). Maintained by the admission controller.
	EstTokens int
	queuePos  int

	// Section 30.2: the request's declared priority class, and
	// its effective class once aging has promoted it (empty
	// while the two agree). Maintained by the admission
	// controller for queued entries.
	Class    string
	effClass string

	// Section 31.1: whether the background output clamp rewrote
	// this request's output cap before proxying. OutCap above
	// already carries the effective (clamped) cap; this flag is
	// why a generating background request will end on schedule.
	Clamped bool
}

// inflightView is one registry entry as GET /admin/now reports it.
type inflightView struct {
	ID              uint64 `json:"id"`
	Requested       string `json:"requested"`
	Role            string `json:"role,omitempty"`
	Served          string `json:"served,omitempty"`
	Backend         string `json:"backend"`
	Path            string `json:"path"`
	Mode            string `json:"mode,omitempty"`
	State           string `json:"state"`
	SecondsInState  int64  `json:"seconds_in_state"`
	EstInputTokens  int    `json:"est_input_tokens,omitempty"`
	EstOutputTokens int    `json:"est_output_tokens,omitempty"`
	EstTokens       int    `json:"est_tokens,omitempty"`
	QueuePosition   int    `json:"queue_position,omitempty"`
	PriorityClass   string `json:"priority_class,omitempty"`
	EffectiveClass  string `json:"effective_class,omitempty"`
	Clamped         bool   `json:"clamped,omitempty"`
}

// inflightRegistry is the mutex-guarded set of in-flight requests.
// In-memory by design, like the activity ring: a live view, not an
// audit trail, and it resets when the process restarts.
type inflightRegistry struct {
	mu      sync.Mutex
	seq     uint64
	entries map[uint64]*inflightEntry
	order   []uint64 // insertion order, for a stable snapshot
	nowFn   func() time.Time
}

func newInflightRegistry() *inflightRegistry {
	return &inflightRegistry{entries: map[uint64]*inflightEntry{}, nowFn: time.Now}
}

// add registers a routed request in the queued state and returns
// its registry id.
func (r *inflightRegistry) add(e inflightEntry) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.nowFn()
	r.seq++
	e.id = r.seq
	e.state = inflightQueued
	e.startedAt = now
	e.stateAt = now
	r.entries[e.id] = &e
	r.order = append(r.order, e.id)
	return e.id
}

// markGenerating moves an entry to the generating state at the
// response's first byte. A repeat call is a no-op: the state clock
// keeps running from the real transition.
func (r *inflightRegistry) markGenerating(id uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[id]; ok && e.state == inflightQueued {
		e.state = inflightGenerating
		e.stateAt = r.nowFn()
	}
}

// remove drops an entry: the request completed or the client went
// away. Removing an unknown id is a no-op.
func (r *inflightRegistry) remove(id uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.entries[id]; !ok {
		return
	}
	delete(r.entries, id)
	for i, oid := range r.order {
		if oid == id {
			r.order = append(r.order[:i], r.order[i+1:]...)
			return
		}
	}
}

// snapshot renders the registry oldest first, each entry carrying
// its whole seconds in its current state.
func (r *inflightRegistry) snapshot() []inflightView {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.nowFn()
	out := make([]inflightView, 0, len(r.order))
	for _, id := range r.order {
		e := r.entries[id]
		v := inflightView{
			ID: e.id, Requested: e.Requested, Role: e.Role, Served: e.Served,
			Backend: e.Backend, Path: e.Path, Mode: e.Mode, State: e.state,
			SecondsInState:  int64(now.Sub(e.stateAt) / time.Second),
			EstInputTokens:  e.InTok,
			EstOutputTokens: e.OutCap,
			EstTokens:       e.EstTokens,
			QueuePosition:   e.queuePos,
			PriorityClass:   e.Class,
			Clamped:         e.Clamped,
		}
		// The effective class is reported only when aging has
		// promoted the entry past its declared class (section
		// 30.5); while the two agree the field stays empty.
		if e.effClass != "" && e.effClass != e.Class {
			v.EffectiveClass = e.effClass
		}
		out = append(out, v)
	}
	return out
}

// countBackend returns every registry entry committed to a
// backend, queued and generating alike. Section 29 uses this
// rather than the section 26 counter, which deliberately does
// not count a budgeted request until admission.
func (r *inflightRegistry) countBackend(backend string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.entries {
		if e.Backend == backend {
			n++
		}
	}
	return n
}

// requestedModel returns the model a registered request named,
// or "" for an unknown id. The admission controller reads it for
// the section 31.2 ABORT log line, which is written on the
// waiter's behalf and names the model the waiter asked for.
func (r *inflightRegistry) requestedModel(id uint64) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[id]; ok {
		return e.Requested
	}
	return ""
}

// setQueuePos records an entry's position in its backend's
// admission queue (section 30): 1 is the head, 0 clears the
// position (admitted, or never queued). Unknown ids are a no-op.
func (r *inflightRegistry) setQueuePos(id uint64, pos int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[id]; ok {
		e.queuePos = pos
	}
}

// setEffectiveClass records a queued entry's aged priority class
// (section 30.2); an empty string clears it (admitted, or never
// queued). Unknown ids are a no-op.
func (r *inflightRegistry) setEffectiveClass(id uint64, class string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[id]; ok {
		e.effClass = class
	}
}

// handleNow serves GET /admin/now (status-indication spec Part C):
// the in-flight snapshot. It follows the section 10 admin rule via
// requireAdmin, like every /admin data endpoint.
func (d *Dispatcher) handleNow(w http.ResponseWriter, r *http.Request) {
	if !d.requireAdmin(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"inflight": d.now.snapshot()})
}
