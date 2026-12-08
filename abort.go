package main

import (
	"context"
	"sort"
	"time"
)

// Preempt-by-abort (SPEC section 31.2): the one fenced exception
// to section 30.2's "priority never interrupts a generation in
// flight." When an interactive request has waited in a budgeted
// backend's admission queue beyond the abort threshold
// (abort_wait_sec, default 60s) and the work blocking it is a
// background generation, Gondola aborts that one generation: it
// cancels the generation's Gondola-held upstream context, which
// the backend sees as an ordinary client disconnect — the
// mechanism llama.cpp already honours, and the reason queued
// and generating client cancels already work.
//
// The plumbing: every admitted request's upstream context is a
// child of its client's context with a Gondola-held cancel,
// registered here against the request's registry id for exactly
// its admitted lifetime (server.go). The registry of generations
// lives on the admission controller — beside the queue that
// waits behind them, not in a second registry — because the
// abort decision is an admission decision: it is evaluated from
// the queue loop, against the queue's own state, on the queue's
// existing probe rhythm (no new goroutine, no tighter polling).
//
// Guardrails (section 31.2): at most one abort per interactive
// wait; a per-backend cooldown equal to the threshold; only a
// declared-interactive waiter can trigger one (aging promotes a
// waiter's queue position, never its identity — the same
// declared-class doctrine as the section 31.1 clamp); only a
// declared-background generation can be aborted, never an
// interactive or normal one; and the abort fires only when
// freeing the candidate would actually admit the waiter —
// Gondola does not kill work that is not the obstacle.

// admittedGen is one admitted request whose upstream call is in
// flight (prefill included: admitted-and-upstream is the
// candidate state, and a monopoliser in prefill is the primary
// target). It is the abort's unit of selection.
type admittedGen struct {
	nowID      uint64
	backend    string
	size       int           // admitted estimate — what its release frees
	class      priorityClass // declared class; only background is abortable
	model      string        // served model, for the ABORT log line
	admittedAt time.Time
	cancel     context.CancelFunc
	aborted    bool      // Gondola has fired this generation's abort
	abortedAt  time.Time // when it fired (the route entry's Ms base)
}

// registerGen records an admitted request's upstream cancel for
// its admitted lifetime. Called by the proxy the moment
// admission succeeds, on budgeted backends only — the abort
// exists only where the admission queue does (section 31.2).
func (a *admissionController) registerGen(nowID uint64, backend string, size int, class priorityClass, model string, cancel context.CancelFunc) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gens[nowID] = &admittedGen{
		nowID: nowID, backend: backend, size: size, class: class,
		model: model, admittedAt: a.nowFn(), cancel: cancel,
	}
}

// unregisterGen drops a generation's registration: the request
// completed, failed, or was itself aborted and unwound. An
// aborted generation is unregistered by its own handler's
// return, after it has read its abort record via genAbort.
func (a *admissionController) unregisterGen(nowID uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.gens, nowID)
}

// genAbort reports whether Gondola aborted the registered
// generation, and if so its admission-to-abort span in
// milliseconds — the aborted route entry's Ms (section 31.2).
// The proxy consults it where the upstream error unwinds: a
// true result with the client's context still live is the
// abort outcome (499, its own label), never a connect failure
// and never a client cancellation.
func (a *admissionController) genAbort(nowID uint64) (int64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	g, ok := a.gens[nowID]
	if !ok || !g.aborted {
		return 0, false
	}
	return g.abortedAt.Sub(g.admittedAt).Milliseconds(), true
}

// abortAction is a planned abort: the guardrail state has
// already been mutated under the controller lock, and fire —
// the log line and the cancel — is left for the caller to run
// outside it.
type abortAction struct {
	logf         func(format string, args ...any)
	cancel       context.CancelFunc
	backend      string
	waiterModel  string
	waitedMs     int64
	abortedModel string
	abortedMs    int64
}

func (act *abortAction) fire() {
	if act.logf != nil {
		act.logf("ABORT backend=%s model=%s waited_ms=%d aborted_model=%s aborted_ms=%d",
			act.backend, act.waiterModel, act.waitedMs, act.abortedModel, act.abortedMs)
	}
	act.cancel()
}

// planAbortLocked evaluates the abort rule for one blocked
// waiter and, when it fires, marks the guardrail state and
// returns the action to fire outside the lock. A nil return is
// the ordinary case: no abort is authorised for this waiter at
// this moment. The waiter is by construction still queued (the
// evaluation runs from its own acquire loop); its client must
// also still be connected — aborting for a client who already
// left is waste wearing a uniform.
func (a *admissionController) planAbortLocked(q *backendQueue, w *admissionWaiter, ctx context.Context) *abortAction {
	if w.class != classInteractive || w.abortUsed {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	now := a.nowFn()
	if now.Sub(w.enqueuedAt) < a.abortWait {
		return nil
	}
	if last, ok := a.lastAbort[q.name]; ok && now.Sub(last) < a.abortWait {
		return nil
	}
	var cands []*admittedGen
	for _, g := range a.gens {
		if g.backend == q.name && g.class == classBackground && !g.aborted && g.nowID != w.nowID {
			cands = append(cands, g)
		}
	}
	// Longest time in the admitted state first (earliest
	// admission; ties by registry id, lowest first): the
	// longest-running background generation is the demonstrated
	// monopoliser, and the one whose client has had the most
	// service.
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].admittedAt.Equal(cands[j].admittedAt) {
			return cands[i].admittedAt.Before(cands[j].admittedAt)
		}
		return cands[i].nowID < cands[j].nowID
	})
	for _, g := range cands {
		if !a.unblocksLocked(q, w, g.size) {
			continue
		}
		g.aborted = true
		g.abortedAt = now
		w.abortUsed = true
		a.lastAbort[q.name] = now
		return &abortAction{
			logf:         a.logf,
			cancel:       g.cancel,
			backend:      q.name,
			waiterModel:  a.reg.requestedModel(w.nowID),
			waitedMs:     now.Sub(w.enqueuedAt).Milliseconds(),
			abortedModel: g.model,
			abortedMs:    now.Sub(g.admittedAt).Milliseconds(),
		}
	}
	return nil
}

// unblocksLocked reports whether freeing freeSize of in-flight
// charge would make waiter w admittable: walking the queue in
// admission order, every waiter ahead of w must fit in turn
// (head-of-line blocking is admission's rule, so a release that
// only admits someone else does not unblock w), and w itself
// must fit behind them. The oversize rule applies at each step:
// a request larger than the budget fits only against an empty
// backend.
func (a *admissionController) unblocksLocked(q *backendQueue, w *admissionWaiter, freeSize int) bool {
	inFlight := a.inflight.charged(q.name) - freeSize
	fits := func(size int) bool {
		if size > q.budget {
			return inFlight == 0
		}
		return inFlight+size <= q.budget
	}
	for _, ahead := range a.admissionOrderLocked(q, a.nowFn()) {
		if !fits(ahead.size) {
			return false
		}
		if ahead == w {
			return true
		}
		inFlight += ahead.size
	}
	return false
}
