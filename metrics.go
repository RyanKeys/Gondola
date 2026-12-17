package main

import (
	"net/http"
	"sync"
	"time"
)

// Auto decision metrics (SPEC.md section 33). The AUTO/SHADOW lines
// already carry every per-decision term; this is the bounded in-memory
// aggregate an operator can read without grepping the log. It records
// no request bodies, has no persistence, and never influences routing.

const decisionRingCapacity = 500

// decisionRecord is one auto decision: shadow would-be verdict or live
// steering verdict. Agreed means the policy's choice matched the route
// the request would otherwise have taken (shadow: the actual Resolve
// route; live: the pre-steering route, i.e. the policy did not steer).
type decisionRecord struct {
	At          time.Time
	Mode        string
	Requested   string
	Backend     string
	Model       string
	Agreed      bool
	Steered     bool
	FailureSec  float64
	Latency     time.Duration
	Candidates  []autoCandidate
	NoCandidate bool
	KeepActual  bool
}

// decisionMetrics is a fixed-capacity ring of recent decisions, newest
// last. Safe for concurrent use. It is a live view, reset on restart.
type decisionMetrics struct {
	mu      sync.Mutex
	entries []decisionRecord
}

func newDecisionMetrics() *decisionMetrics { return &decisionMetrics{} }

func (m *decisionMetrics) record(r decisionRecord) {
	if m == nil {
		return
	}
	if r.At.IsZero() {
		r.At = time.Now()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, r)
	if len(m.entries) > decisionRingCapacity {
		m.entries = m.entries[len(m.entries)-decisionRingCapacity:]
	}
}

// summary aggregates the ring: decision count, steering agreement,
// average scorer latency, and how often each backend was chosen.
func (m *decisionMetrics) summary() map[string]any {
	if m == nil {
		return map[string]any{
			"recent_decisions":        0,
			"steering_agreements":     0,
			"steering_disagreements":  0,
			"steering_agreement_rate": 0.0,
			"steered_decisions":       0,
			"avg_decision_latency_ms": 0.0,
			"chosen_backends":         map[string]int{},
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.entries)
	agreed, steered := 0, 0
	var latency time.Duration
	chosen := map[string]int{}
	for _, e := range m.entries {
		if e.Agreed {
			agreed++
		}
		if e.Steered {
			steered++
		}
		latency += e.Latency
		if e.Backend != "" {
			chosen[e.Backend]++
		}
	}
	rate := 0.0
	avgMs := 0.0
	if n > 0 {
		rate = float64(agreed) / float64(n)
		avgMs = float64(latency.Microseconds()) / 1000.0 / float64(n)
	}
	return map[string]any{
		"recent_decisions":        n,
		"steering_agreements":     agreed,
		"steering_disagreements":  n - agreed,
		"steering_agreement_rate": rate,
		"steered_decisions":       steered,
		"avg_decision_latency_ms": avgMs,
		"chosen_backends":         chosen,
	}
}

// chosenFailureSec returns the winner's failure term, the single
// "failure factor" the AUTO line shows for the chosen candidate.
func chosenFailureSec(dec autoDecision) float64 {
	if dec.Backend == "" {
		return 0
	}
	for _, cand := range dec.Candidates {
		if cand.Backend == dec.Backend {
			return cand.FailureSec
		}
	}
	return 0
}

// failurePenaltyState reports the current decayed failure penalty and
// contributing count per configured backend. It uses the current
// mode's auto policy knobs when it declares one, else the config's auto
// policy, else the documented defaults — the same window the scorer and
// wake path use.
func (d *Dispatcher) failurePenaltyState() map[string]any {
	out := map[string]any{}
	if d == nil || d.cfg == nil || d.failures == nil {
		return out
	}
	window, pen := defaultFailureWindowSec, defaultFailurePenaltySec
	if d.modes != nil {
		_, mode := d.modes.Current()
		if p, ok := mode.autoPolicy(); ok {
			if p.FailureWindowSec > 0 {
				window = p.FailureWindowSec
			}
			if p.FailurePenaltySec > 0 {
				pen = p.FailurePenaltySec
			}
		} else if p, ok := d.cfg.AutoPolicy(); ok {
			if p.FailureWindowSec > 0 {
				window = p.FailureWindowSec
			}
			if p.FailurePenaltySec > 0 {
				pen = p.FailurePenaltySec
			}
		}
	}
	now := time.Now()
	downWindow := time.Duration(window * float64(time.Second))
	for _, name := range d.cfg.BackendNames() {
		p, n := d.failures.penalty(name, now, window, pen)
		out[name] = map[string]any{
			"penalty_sec":       p,
			"recent_failures":   n,
			"service_down":      d.failures.serviceDownWithin(name, now, downWindow),
			"failure_window_s":  window,
			"failure_penalty_s": pen,
		}
	}
	return out
}

// handleMetrics is the read-only summary endpoint (SPEC.md section 33).
func (d *Dispatcher) handleMetrics(w http.ResponseWriter, r *http.Request) {
	out := d.metrics.summary()
	out["failure_penalties"] = d.failurePenaltyState()
	writeJSON(w, http.StatusOK, out)
}
