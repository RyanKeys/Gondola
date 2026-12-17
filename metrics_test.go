package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDecisionMetricsRingIsBounded(t *testing.T) {
	m := newDecisionMetrics()
	for i := 0; i < decisionRingCapacity+17; i++ {
		m.record(decisionRecord{
			Backend: "Anton", Agreed: i%2 == 0, FailureSec: float64(i),
			Latency:    time.Duration(i) * time.Millisecond,
			Candidates: []autoCandidate{{Backend: "Anton", FailureSec: float64(i)}},
		})
	}
	if len(m.entries) != decisionRingCapacity {
		t.Fatalf("ring holds %d entries, want %d", len(m.entries), decisionRingCapacity)
	}
	if got := m.entries[0].FailureSec; got != 17 {
		t.Fatalf("oldest retained failure term = %v, want 17", got)
	}
	if got := m.entries[len(m.entries)-1].FailureSec; got != float64(decisionRingCapacity+16) {
		t.Fatalf("newest failure term = %v", got)
	}
	if got := m.entries[0].Candidates[0].FailureSec; got != 17 {
		t.Fatalf("candidate terms not retained: got %v", got)
	}
	s := m.summary()
	if s["recent_decisions"] != decisionRingCapacity {
		t.Fatalf("summary count = %v, want %d", s["recent_decisions"], decisionRingCapacity)
	}
}

func TestDecisionMetricsAgreementAndLatency(t *testing.T) {
	m := newDecisionMetrics()
	m.record(decisionRecord{Backend: "Anton", Agreed: true, Latency: 2 * time.Millisecond})
	m.record(decisionRecord{Backend: "Jarvis", Agreed: false, Steered: true, Latency: 4 * time.Millisecond})
	m.record(decisionRecord{Backend: "Anton", Agreed: true, Latency: 6 * time.Millisecond})

	s := m.summary()
	if s["recent_decisions"] != 3 {
		t.Fatalf("recent_decisions = %v, want 3", s["recent_decisions"])
	}
	if s["steering_agreements"] != 2 || s["steering_disagreements"] != 1 {
		t.Fatalf("agreement counts = %v/%v, want 2/1", s["steering_agreements"], s["steering_disagreements"])
	}
	if rate := s["steering_agreement_rate"].(float64); rate < 0.666 || rate > 0.667 {
		t.Fatalf("agreement rate = %v, want 2/3", rate)
	}
	if avg := s["avg_decision_latency_ms"].(float64); avg != 4 {
		t.Fatalf("avg latency = %v ms, want 4", avg)
	}
	if s["steered_decisions"] != 1 {
		t.Fatalf("steered_decisions = %v, want 1", s["steered_decisions"])
	}
	chosen := s["chosen_backends"].(map[string]int)
	if chosen["Anton"] != 2 || chosen["Jarvis"] != 1 {
		t.Fatalf("chosen backends = %v", chosen)
	}
}

func TestFailurePenaltyState(t *testing.T) {
	d := NewDispatcher(autoTestConfig(t))
	d.failures.record("Jarvis", time.Now().Add(-45*time.Second))
	d.noteBackendServiceDown("Jarvis")

	state := d.failurePenaltyState()
	jarvis, ok := state["Jarvis"].(map[string]any)
	if !ok {
		t.Fatalf("no Jarvis penalty state: %v", state)
	}
	if p := jarvis["penalty_sec"].(float64); p < 55 || p > 65 {
		t.Fatalf("Jarvis penalty = %v, want ~60", p)
	}
	if jarvis["recent_failures"] != 1 {
		t.Fatalf("Jarvis recent_failures = %v, want 1", jarvis["recent_failures"])
	}
	if jarvis["service_down"] != true {
		t.Fatalf("Jarvis service_down = %v, want true", jarvis["service_down"])
	}
	anton := state["Anton"].(map[string]any)
	if anton["penalty_sec"] != 0.0 || anton["recent_failures"] != 0 {
		t.Fatalf("Anton should be clean: %v", anton)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	d := NewDispatcher(autoTestConfig(t))
	d.metrics.record(decisionRecord{
		Mode: "auto", Requested: "coder", Backend: "Jarvis", Model: "qwen3-coder:30b",
		Agreed: true, Latency: 3 * time.Millisecond,
		Candidates: []autoCandidate{{Backend: "Jarvis", FailureSec: 12}},
	})

	rec := httptest.NewRecorder()
	d.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode metrics: %v", err)
	}
	if body["recent_decisions"] != 1.0 {
		t.Fatalf("recent_decisions = %v, want 1", body["recent_decisions"])
	}
	if body["steering_agreement_rate"] != 1.0 {
		t.Fatalf("steering_agreement_rate = %v, want 1", body["steering_agreement_rate"])
	}
	if _, ok := body["failure_penalties"].(map[string]any); !ok {
		t.Fatalf("failure_penalties missing or wrong shape: %v", body["failure_penalties"])
	}
}
