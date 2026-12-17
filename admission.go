package main

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Admission control (SPEC section 30: stage A built the core —
// budget accounting, the queue, the oversize rule, queued-cancel
// removal, and the wake interaction; stage B adds priority
// classes, the X-Priority header, and aging; stage C adds the
// honest cancellation labels, recorded in server.go where the
// queued wait returns). Section 31.2's preempt-by-abort is
// planned from this file's queue loop; its registry of admitted
// generations lives in abort.go.
//
// A backend with a declared max_context has a token budget.
// Gondola tracks the sum of admitted-but-unfinished requests'
// estimated sizes against it, and a routed request that does not
// fit the currently-free budget waits in the queue below instead
// of being passed upstream to be killed by the backend's context
// pool (the 2026-12-07 incident the section is written from).
// Admission is a WHEN decision taken after routing's WHERE/WHAT
// decision is final: it never changes the backend, the model, or
// a single byte of the request (section 30.6), and priority orders
// admission only — it never interrupts a request already
// generating, never moves a request to another backend, and
// never substitutes a model (section 30.2).
//
// The queue lives in the in-flight registry (now.go): a waiting
// request's registry entry carries its queue position and
// priority classes, so the queued state Part C drafted has a real
// referent. Token sums live in the inflightCounter beside the
// section 26 counts (auto.go), per section 30.1.

// admissionProbeInterval is how often the head waiter of a queue
// re-probes its backend's liveness. It exists for one case: a
// backend that dies while requests sit queued for it (section
// 30.2.3) is observed up again without any completion to trigger
// a re-check. Every other transition is broadcast-driven.
const admissionProbeInterval = time.Second

// priorityClass is a section 30.2 queue class. The zero value is
// the highest class, so ordering is a plain integer comparison:
// interactive before normal before background.
type priorityClass int

const (
	classInteractive priorityClass = iota
	classNormal
	classBackground
)

func (p priorityClass) String() string {
	switch p {
	case classInteractive:
		return "interactive"
	case classNormal:
		return "normal"
	case classBackground:
		return "background"
	}
	return ""
}

// parsePriorityClass validates an X-Priority header value. The
// second return is false for anything unrecognised: per section
// 30.2 the role default then stands — a header a client got wrong
// must not become a routing failure (the section 27.4 X-Min-Class
// precedent).
func parsePriorityClass(s string) (priorityClass, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "interactive":
		return classInteractive, true
	case "normal":
		return classNormal, true
	case "background":
		return classBackground, true
	}
	return classNormal, false
}

// rolePriorityClass maps a role (or a section 27 classified class,
// which is a role name) to its section 30.2 default class: brain
// is Ryan typing, coder and heavy are the lane and the cron,
// utility is ordinary traffic. Any other role name is normal —
// the sane default for a role the table does not name.
func rolePriorityClass(role string) priorityClass {
	switch role {
	case "brain":
		return classInteractive
	case "coder", "heavy":
		return classBackground
	}
	return classNormal
}

// requestPriorityClass resolves one request's section 30.2 class:
// the X-Priority header when it carries a recognised value, then
// an X-Backend pin (normal — a pin is an explicit named route,
// per the section 30.2 table), then the section 27 classified
// class, then the named role's default, then normal for an
// explicit named model or a model-less request.
func requestPriorityClass(cfg *Config, r *http.Request, routeModel string, cls *classification) priorityClass {
	if p, ok := parsePriorityClass(r.Header.Get("X-Priority")); ok {
		return p
	}
	if r.Header.Get("X-Backend") != "" {
		return classNormal
	}
	if cls != nil {
		return rolePriorityClass(cls.Class)
	}
	if _, isRole := cfg.Roles[routeModel]; isRole {
		return rolePriorityClass(routeModel)
	}
	return classNormal
}

// admissionWaiter is one queued request. Waiters are kept in
// arrival order; who the head is — and the queue positions the
// registry publishes — is computed from the waiters' classes,
// aging, and original enqueue times at every state change
// (section 30.2), never by re-sorting the slice.
type admissionWaiter struct {
	size       int  // estimated size (input + reserved output, section 30.1)
	mayWake    bool // this request may wake its backend (mode wake switch + backend MAC, as ensureUp evaluates them)
	nowID      uint64
	class      priorityClass // declared class (role default or X-Priority)
	enqueuedAt time.Time     // original enqueue time: the FIFO tie-break, never aged
	abortUsed  bool          // section 31.2: this wait has already authorised its one abort
}

// backendQueue is one budgeted backend's admission state.
type backendQueue struct {
	name    string
	budget  int
	queue   []*admissionWaiter // arrival order; head selection is by class, then enqueue time
	changed chan struct{}      // closed and replaced on every state change
}

// admissionController owns every budgeted backend's queue. One
// mutex guards all queues; waiters sleep on the per-backend
// changed channel, never on timers (the liveness probe is the one
// exception, above).
type admissionController struct {
	mu       sync.Mutex
	inflight *inflightCounter
	reg      *inflightRegistry
	queues   map[string]*backendQueue // only backends with a declared budget
	aging    time.Duration            // section 30.2 aging step (queue_aging_sec, defaulted)
	nowFn    func() time.Time         // the aging clock; tests substitute a fake

	// Section 31.2 (preempt-by-abort): the admitted generations
	// Gondola may end, the per-backend cooldown, and the log
	// sink (wired by NewDispatcher; nil in unit tests).
	abortWait time.Duration // threshold (abort_wait_sec, defaulted); also the cooldown span
	gens      map[uint64]*admittedGen
	lastAbort map[string]time.Time
	logf      func(format string, args ...any)
}

func newAdmissionController(cfg *Config, inflight *inflightCounter, reg *inflightRegistry) *admissionController {
	a := &admissionController{
		inflight:  inflight,
		reg:       reg,
		queues:    map[string]*backendQueue{},
		aging:     cfg.queueAging(),
		nowFn:     time.Now,
		abortWait: cfg.abortWait(),
		gens:      map[uint64]*admittedGen{},
		lastAbort: map[string]time.Time{},
	}
	for _, name := range cfg.BackendNames() {
		if budget := cfg.Backends[name].MaxContext; budget > 0 {
			a.queues[name] = &backendQueue{name: name, budget: budget, changed: make(chan struct{})}
		}
	}
	return a
}

// budget returns the backend's admission budget, or 0 when the
// backend declares no max_context — no admission control, and
// pass-through exactly as before section 30 (section 30.1: with
// no declared budget gondola does not guess one).
func (a *admissionController) budget(backend string) int {
	if q, ok := a.queues[backend]; ok {
		return q.budget
	}
	return 0
}

// fitsLocked reports whether size may be admitted now: within
// the free budget, or — the oversize rule (section 30.2, decision
// D2) — larger than the whole budget but the backend is empty,
// the only state in which such a request can ever run.
func (a *admissionController) fitsLocked(q *backendQueue, size int) bool {
	inFlight := a.inflight.charged(q.name)
	if size > q.budget {
		return inFlight == 0
	}
	return inFlight+size <= q.budget
}

// broadcastLocked wakes every waiter of the queue to re-check
// its admission condition.
func (a *admissionController) broadcastLocked(q *backendQueue) {
	close(q.changed)
	q.changed = make(chan struct{})
}

// effectiveClassLocked computes a waiter's aged class (section
// 30.2, decision D4): one step up per aging interval waited,
// capped at interactive. Aging is computed from the enqueue
// timestamp at admission time — no timers, no goroutine, nothing
// to leak — and the FIFO tie-break always uses the ORIGINAL
// enqueue time, so an aged waiter stands in its promoted class's
// FIFO at the moment it first queued.
func (a *admissionController) effectiveClassLocked(w *admissionWaiter, now time.Time) priorityClass {
	if a.aging <= 0 {
		return w.class
	}
	steps := int(now.Sub(w.enqueuedAt) / a.aging)
	if steps <= 0 {
		return w.class
	}
	if eff := w.class - priorityClass(steps); eff > classInteractive {
		return eff
	}
	return classInteractive
}

// admissionOrderLocked returns the queue in admission order:
// highest effective class first, FIFO by original enqueue time
// within a class (section 30.2). The sort is stable, so waiters
// equal on both keys keep arrival order.
func (a *admissionController) admissionOrderLocked(q *backendQueue, now time.Time) []*admissionWaiter {
	out := make([]*admissionWaiter, len(q.queue))
	copy(out, q.queue)
	sort.SliceStable(out, func(i, j int) bool {
		ci, cj := a.effectiveClassLocked(out[i], now), a.effectiveClassLocked(out[j], now)
		if ci != cj {
			return ci < cj
		}
		return out[i].enqueuedAt.Before(out[j].enqueuedAt)
	})
	return out
}

// headLocked returns the waiter admission would take next, or
// nil for an empty queue.
func (a *admissionController) headLocked(q *backendQueue, now time.Time) *admissionWaiter {
	if len(q.queue) == 0 {
		return nil
	}
	return a.admissionOrderLocked(q, now)[0]
}

// refreshPositionsLocked republishes queue positions and
// effective classes to the registry, in admission order:
// position 1 is the head — the waiter admission takes next.
func (a *admissionController) refreshPositionsLocked(q *backendQueue) {
	now := a.nowFn()
	for i, w := range a.admissionOrderLocked(q, now) {
		a.reg.setQueuePos(w.nowID, i+1)
		a.reg.setEffectiveClass(w.nowID, a.effectiveClassLocked(w, now).String())
	}
}

// removeLocked drops a waiter from the queue (its client left).
func (a *admissionController) removeLocked(q *backendQueue, w *admissionWaiter) {
	for i, ow := range q.queue {
		if ow == w {
			q.queue = append(q.queue[:i], q.queue[i+1:]...)
			return
		}
	}
}

// queued reports how many requests wait for the backend
// (test introspection and logging).
func (a *admissionController) queued(backend string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if q, ok := a.queues[backend]; ok {
		return len(q.queue)
	}
	return 0
}

// acquire blocks until size is admitted to the backend, charging
// the estimate to the in-flight token sum, or until the client's
// context ends. The oversize return reports an admit-alone
// admission (section 30.2) so the caller can log the exception.
// up probes the backend's liveness and is consulted only for a
// waiter that queued while the backend was up (see below); a nil
// up means "treat as up" (unit tests of pure accounting).
//
// Priority (section 30.2) orders admission only: when budget
// frees, the head is the waiter with the highest effective class
// (aging included), FIFO by original enqueue time within the
// class. A waiter that is not the head sleeps on, however well it
// would fit — head-of-line blocking is what keeps the budget
// accounting and the class order the same fact. Admission
// itself never interrupts a request already admitted; the one
// fenced exception is section 31.2's preempt-by-abort, planned
// from this loop when an interactive waiter crosses its
// threshold (abort.go).
//
// Wake interaction (section 30.2.3): a fresh arrival never queues
// behind a wake. When the queue is empty and the request fits —
// including an oversize request facing an empty backend — it is
// admitted at once, liveness unchecked: the ordinary synchronous
// wake path (ensureUp) follows in the proxy, exactly as before
// section 30. Only a request that actually queued is gated on
// liveness when its turn comes: if the backend died while it
// waited, it is admitted when the backend is observed up again,
// or at once when it may wake the backend itself — it is never
// failed for the backend's death and never rerouted.
func (a *admissionController) acquire(ctx context.Context, backend string, size int, class priorityClass, mayWake bool, up func() bool, nowID uint64) (oversize bool, err error) {
	a.mu.Lock()
	q, ok := a.queues[backend]
	if !ok {
		a.mu.Unlock()
		return false, nil
	}
	// Fast path: nobody waiting, and it fits (or runs alone).
	if len(q.queue) == 0 && a.fitsLocked(q, size) {
		a.inflight.charge(backend, size)
		a.mu.Unlock()
		return size > q.budget, nil
	}
	w := &admissionWaiter{size: size, mayWake: mayWake, nowID: nowID, class: class, enqueuedAt: a.nowFn()}
	q.queue = append(q.queue, w)
	a.refreshPositionsLocked(q)
	a.broadcastLocked(q)
	ticker := time.NewTicker(admissionProbeInterval)
	defer ticker.Stop()
	for {
		changed := q.changed
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			// Cancellation while queued (section 30.3): the
			// request leaves the queue at once. It never held
			// budget — the charge happens only at admission —
			// and no upstream request is ever built for it.
			a.mu.Lock()
			a.removeLocked(q, w)
			a.reg.setQueuePos(nowID, 0)
			a.reg.setEffectiveClass(nowID, "")
			a.refreshPositionsLocked(q)
			a.broadcastLocked(q)
			a.mu.Unlock()
			return false, ctx.Err()
		case <-changed:
		case <-ticker.C:
		}
		a.mu.Lock()
		a.refreshPositionsLocked(q)
		if a.headLocked(q, a.nowFn()) != w || !a.fitsLocked(q, w.size) {
			// Blocked. Section 31.2: an interactive waiter past
			// the abort threshold may depose the one background
			// generation whose release would admit it. Planning
			// happens here, under the lock (it mutates the
			// guardrail state); firing — the ABORT log line and
			// the cancel — happens outside it. The cancelled
			// generation's unwind releases its charge and
			// broadcasts, which wakes this loop to re-check.
			if act := a.planAbortLocked(q, w, ctx); act != nil {
				a.mu.Unlock()
				act.fire()
				a.mu.Lock()
			}
			continue
		}
		// Head of the queue, and it fits. The liveness gate: a
		// queued request whose backend died underneath it waits
		// for the backend's return unless it may wake it.
		a.mu.Unlock()
		upNow := up == nil || up()
		a.mu.Lock()
		if !upNow && !w.mayWake {
			continue
		}
		if a.headLocked(q, a.nowFn()) != w || !a.fitsLocked(q, w.size) {
			continue
		}
		a.removeLocked(q, w)
		a.inflight.charge(backend, w.size)
		a.reg.setQueuePos(nowID, 0)
		a.reg.setEffectiveClass(nowID, "")
		a.refreshPositionsLocked(q)
		a.broadcastLocked(q)
		a.mu.Unlock()
		return w.size > q.budget, nil
	}
}

// admissionEstimate returns the section 30.1 estimated size of
// one request to backend/served: the section 26 input estimate
// plus the section 26.11a shared reserved output — the
// estimator's view of the request, not a second accounting, so
// scoring and admission can never disagree about how big a
// request is. The prior window comes from the current mode's
// auto policy when it declares one, else the config's auto
// policy, else the section 26.11a defaults.
func (d *Dispatcher) admissionEstimate(mode ModeCfg, requested, role, backend, served string, inTok, outCap int) int {
	policy, ok := mode.autoPolicy()
	if !ok {
		policy, _ = d.cfg.AutoPolicy()
	}
	priors := d.outputPriors(policy)
	prior := sharedOutputPrior(d.cfg.candidateModels(requested, role), priors)
	if servedPrior := priors[priorKey(backend, served)]; servedPrior > prior {
		prior = servedPrior
	}
	return inTok + estOutputTokens(outCap, prior)
}

// release returns an admitted request's estimate to the free
// budget and wakes the queue: admission happens as in-flight
// work completes.
func (a *admissionController) release(backend string, size int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inflight.uncharge(backend, size)
	if q, ok := a.queues[backend]; ok {
		a.broadcastLocked(q)
	}
}
