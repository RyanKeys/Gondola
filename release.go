package main

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"
)

// Mode-exit release (SPEC.md section 29): the mirror of section
// 24. Warm residency asserts models on machines in service; this
// releases every resident model from a llama.cpp router backend
// that a successful mode transition takes out of service. The
// transition only queues work — an attempt runs in its own
// goroutine, and the section 24 maintenance tick retries a
// release deferred for traffic. Release holds no wake machinery,
// never reroutes or substitutes anything, and never unloads
// under a request Gondola has committed to the backend.

// modeActive is the one config-level definition of "active in a
// mode", shared by warm residency (section 24.6) and mode-exit
// release (section 29):
//
//   - An ordinary mode activates its default and the backends its
//     role assignments name. A backend reachable only by an
//     X-Backend pin, a bare alias, or a model-family prefix is
//     on-call, not active: the mode itself assigns it nothing.
//   - A `policy: auto` mode activates every configured backend.
//     That is what the scorer does, not a simplification:
//     evaluateAuto scores every backend for a role or model-less
//     request, and any backend that is up can win regardless of
//     the mode's default or (replaced) role assignments; a down
//     backend with a MAC can also win and be woken when the mode
//     allows waking and the role is in wake_for_roles. Per-request
//     exclusions (down with no wake path, an observed VRAM fit
//     ceiling, no evidence for one explicit model) are dynamic
//     scoring facts, so they do not shrink the config-level set
//     a later request can route to.
func (c *Config) modeActive(mode ModeCfg, backend string) bool {
	if _, ok := c.Backends[backend]; !ok {
		return false
	}
	if mode.Policy == "auto" {
		return true
	}
	if mode.Default == backend {
		return true
	}
	for _, b := range mode.Roles {
		if b == backend {
			return true
		}
	}
	return false
}

// pendingRelease is one backend's queued exit. id distinguishes
// a re-queued exit from the attempt an earlier exit started, so
// a flip back and away again can never let the old attempt
// delete or act for the new pending entry.
type pendingRelease struct {
	id      uint64
	backend string
	from    string
	to      string
}

// modeExitReleases is section 29's runtime state. mu guards the
// pending set; tickMu serializes attempts (the immediate
// goroutine and the maintenance tick can never unload the same
// backend twice); gates are the per-backend traffic gates.
//
// A proxied request holds its backend's gate read-locked from
// just after it enters the in-flight registry until the handler
// returns. Release first checks the registry (queued and
// generating alike), then TryLocks the gate: a request that
// registered and took the gate between the check and the try
// makes the try fail, and a request that arrives after the try
// waits at the gate until the unload is over. There is therefore
// no window in which an unload and a Gondola-committed request
// to the same backend run at once.
type modeExitReleases struct {
	mu      sync.Mutex
	tickMu  sync.Mutex
	seq     uint64
	pending map[string]pendingRelease
	gates   map[string]*sync.RWMutex
	// kick starts an immediate attempt after a transition queues
	// one. It is a field so tests can drive releaseTick by hand.
	kick func()
}

func newModeExitReleases(cfg *Config) *modeExitReleases {
	r := &modeExitReleases{
		pending: map[string]pendingRelease{},
		gates:   map[string]*sync.RWMutex{},
	}
	for _, name := range cfg.BackendNames() {
		r.gates[name] = &sync.RWMutex{}
	}
	return r
}

// trafficGate returns the backend's section 29 gate.
func (r *modeExitReleases) trafficGate(backend string) *sync.RWMutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.gates[backend]
	if !ok {
		g = &sync.RWMutex{}
		r.gates[backend] = g
	}
	return g
}

// releaseClient bounds one unload call, on the section 28 router
// client's precedent. Observation reuses warmProbeClient; neither
// is the unbounded proxy client.
var releaseClient = &http.Client{Timeout: 10 * time.Second}

// queueModeExitReleases records one successful mode transition.
// Backends active again have any deferred release cancelled;
// backends that left the active set are queued (router dialect),
// noted once (any other dialect), or left alone (the per-backend
// opt-out). It does no network work itself, so the mode switch
// that called it can neither block nor fail on a release.
func (d *Dispatcher) queueModeExitReleases(from, to string) {
	oldMode, okOld := d.cfg.Modes[from]
	newMode, okNew := d.cfg.Modes[to]
	if !okOld || !okNew || from == to {
		return
	}
	var unsupported []pendingRelease
	queued := false
	d.releases.mu.Lock()
	for _, name := range d.cfg.BackendNames() {
		if d.cfg.modeActive(newMode, name) {
			// A flip back before a deferred release drained
			// cancels it: the backend is in service again.
			delete(d.releases.pending, name)
			continue
		}
		if !d.cfg.modeActive(oldMode, name) {
			continue
		}
		bcfg := d.cfg.Backends[name]
		if !bcfg.releaseOnModeExit() {
			continue
		}
		d.releases.seq++
		p := pendingRelease{id: d.releases.seq, backend: name, from: from, to: to}
		if !bcfg.IsOpenAI() {
			unsupported = append(unsupported, p)
			continue
		}
		d.releases.pending[name] = p
		queued = true
	}
	kick := d.releases.kick
	d.releases.mu.Unlock()
	for _, p := range unsupported {
		d.noteReleaseUnsupported(p)
	}
	if queued && kick != nil {
		kick()
	}
}

// noteReleaseUnsupported is the one loud note a non-router
// backend gets per mode exit (section 29): unload is a router-API
// operation, so its models stay where they are, said out loud
// rather than silently skipped. The pending entry is dropped by
// the caller, so the maintenance tick never repeats it.
func (d *Dispatcher) noteReleaseUnsupported(p pendingRelease) {
	d.logf("RELEASE-UNSUPPORTED backend=%s modes=%s->%s: not a llama.cpp router; models left resident",
		p.backend, p.from, p.to)
	d.activity.add(activityEntry{
		Kind: "release", Mode: p.to, Backend: p.backend,
		Detail: fmt.Sprintf("mode-exit release unsupported: backend is not a llama.cpp router; models left resident (%s -> %s)", p.from, p.to),
	})
}

// stillPending reports whether p is still the backend's queued
// exit — false once a flip back cancelled it or a later exit
// replaced it.
func (d *Dispatcher) stillPending(p pendingRelease) bool {
	d.releases.mu.Lock()
	defer d.releases.mu.Unlock()
	cur, ok := d.releases.pending[p.backend]
	return ok && cur.id == p.id
}

func (d *Dispatcher) dropRelease(p pendingRelease) {
	d.releases.mu.Lock()
	defer d.releases.mu.Unlock()
	if cur, ok := d.releases.pending[p.backend]; ok && cur.id == p.id {
		delete(d.releases.pending, p.backend)
	}
}

// releaseTick attempts every pending release once. It runs in its
// own goroutine right after a transition queues work, and again
// on every section 24 maintenance pass, which is the retry
// cadence for a backend that had not drained. Attempts are
// serialized, and every error stays inside the tick.
func (d *Dispatcher) releaseTick() {
	d.releases.tickMu.Lock()
	defer d.releases.tickMu.Unlock()
	// Reading the current mode first also surfaces a TTL expiry
	// into the pending set before the snapshot, so this pass
	// attempts it.
	_, mode := d.modes.Current()
	d.releases.mu.Lock()
	pending := make([]pendingRelease, 0, len(d.releases.pending))
	for _, name := range d.cfg.BackendNames() {
		if p, ok := d.releases.pending[name]; ok {
			pending = append(pending, p)
		}
	}
	d.releases.mu.Unlock()
	for _, p := range pending {
		if d.cfg.modeActive(mode, p.backend) {
			d.dropRelease(p) // active again: never release it
			continue
		}
		if d.attemptRelease(p) {
			d.dropRelease(p)
		}
	}
}

// attemptRelease makes one release attempt and reports whether
// the pending entry is finished. Unfinished means exactly one
// of: traffic has not drained, a model is still loading, or a
// router call failed transiently — all retried on the next
// maintenance tick, unbounded but logged. An unreachable backend
// is finished silently: it is off or asleep, there is nothing
// resident to free, and this path holds no wake machinery.
func (d *Dispatcher) attemptRelease(p pendingRelease) bool {
	bcfg := d.cfg.Backends[p.backend]
	if n := d.now.countBackend(p.backend); n > 0 {
		d.logf("RELEASE-DEFER backend=%s modes=%s->%s reason=inflight count=%d", p.backend, p.from, p.to, n)
		return false
	}
	gate := d.releases.trafficGate(p.backend)
	if !gate.TryLock() {
		d.logf("RELEASE-DEFER backend=%s modes=%s->%s reason=traffic", p.backend, p.from, p.to)
		return false
	}
	defer gate.Unlock()
	if n := d.now.countBackend(p.backend); n > 0 {
		// A request registered between the first check and the
		// gate and is waiting at it; let it run and retry later.
		d.logf("RELEASE-DEFER backend=%s modes=%s->%s reason=inflight count=%d", p.backend, p.from, p.to, n)
		return false
	}
	if !d.stillPending(p) {
		return true
	}
	if bcfg.Group != "" {
		// Section 25: the group is one physical GPU. A peer
		// request holding the group lock defers this release
		// exactly as the backend's own traffic does; the try
		// never blocks, and no swap or agent call is made.
		if g, ok := d.groups[bcfg.Group]; ok {
			if !g.mu.TryLock() {
				d.logf("RELEASE-DEFER backend=%s modes=%s->%s reason=group-traffic group=%s", p.backend, p.from, p.to, bcfg.Group)
				return false
			}
			defer g.mu.Unlock()
		}
	}
	if !reachable(warmProbeClient, bcfg) {
		return true // asleep or down: skipped silently, never woken
	}
	models, err := fetchRouterModels(warmProbeClient, bcfg)
	if err != nil {
		if errors.Is(err, errNotRouter) {
			d.noteReleaseUnsupported(p)
			return true
		}
		d.logf("RELEASE-FAIL backend=%s modes=%s->%s err=%v", p.backend, p.from, p.to, err)
		return false
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	done := true
	for _, m := range models {
		if m.Loading {
			// A load someone else started is not resident yet
			// and not Gondola's to interrupt; the next tick
			// releases it once it lands.
			d.logf("RELEASE-DEFER backend=%s model=%s modes=%s->%s reason=loading", p.backend, m.ID, p.from, p.to)
			done = false
			continue
		}
		if !m.Loaded {
			continue
		}
		if !d.stillPending(p) {
			return true // cancelled mid-attempt: stop here
		}
		if err := postRouterModel(releaseClient, bcfg, "unload", m.ID); err != nil {
			if errors.Is(err, errNotRouter) {
				d.noteReleaseUnsupported(p)
				return true
			}
			d.logf("RELEASE-FAIL backend=%s model=%s modes=%s->%s err=%v", p.backend, m.ID, p.from, p.to, err)
			done = false
			continue
		}
		d.warm.markUnloaded(p.backend, m.ID)
		d.logf("RELEASE backend=%s model=%s modes=%s->%s", p.backend, m.ID, p.from, p.to)
		// Kind "release" is an admin event, like section 24's
		// warm note: throughput counts only "route" entries and
		// the section 26.11 priors only "response" entries, so
		// release traffic enters no traffic statistic.
		d.activity.add(activityEntry{
			Kind: "release", Mode: p.to, Backend: p.backend, Served: m.ID,
			Detail: fmt.Sprintf("mode-exit release: model unloaded (%s -> %s)", p.from, p.to),
		})
	}
	return done
}
