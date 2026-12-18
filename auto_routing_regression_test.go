package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Incident 2026-12-15: Anton's short-turn history gave it a
// 504-token prior and JARVIS a 1,168-token prior, so 36 tok/s
// falsely beat 46 tok/s. Candidates must price the same request.
func TestAutoSharedOutputPriorHigherTPSWins(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	anton := sigUp(map[string]int64{"qwen3:8b": 6 << 30})
	anton.TPS["qwen3:8b"] = 36
	jarvis := sigUp(map[string]int64{"qwen3:14b": 9 << 30})
	jarvis.TPS["qwen3:14b"] = 46
	req := autoRequest{
		Requested: "brain", Role: "brain", ActualBackend: "Jarvis", ActualServed: "qwen3:14b",
		EstOutputTokens: 34000,
		OutputPrior: map[string]int{
			priorKey("Anton", "qwen3:8b"):   504,
			priorKey("Jarvis", "qwen3:14b"): 1168,
		},
	}
	dec := c.evaluateAuto(p, req, map[string]backendSignals{"Anton": anton, "Jarvis": jarvis})
	if dec.Backend != "Jarvis" {
		t.Fatalf("winner = %s, want Jarvis; candidates %+v factor %q", dec.Backend, dec.Candidates, dec.TopFactor)
	}
	for _, cand := range dec.Candidates {
		want := 1168 / cand.TPS
		if cand.GenSec != want {
			t.Errorf("%s gen = %v, want shared-prior %v", cand.Backend, cand.GenSec, want)
		}
	}
}

// A request already routed (even while queued/admitted) must be
// visible despite the 10-second probe cache, sending the next
// concurrent request to the idle backend when scores warrant it.
func TestAutoConcurrentRequestRoutesToIdleBackend(t *testing.T) {
	rec := &servedRecorder{served: map[string][]string{}}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	backend := func(name, model string, block bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_, _ = w.Write([]byte(`{"version":"0"}`))
			case "/api/ps":
				_ = json.NewEncoder(w).Encode(map[string]any{"models": []map[string]any{{"name": model, "size_vram": 6 << 30}}})
			default:
				raw, _ := io.ReadAll(r.Body)
				var body struct {
					Model string `json:"model"`
				}
				_ = json.Unmarshal(raw, &body)
				rec.add(name, body.Model)
				if block {
					once.Do(func() { close(entered) })
					<-release
				}
				_, _ = w.Write([]byte(`{"response":"ok","eval_count":10,"eval_duration":1000000000}`))
			}
		}))
	}
	anton := backend("Anton", "qwen3:8b", false)
	defer anton.Close()
	jarvis := backend("Jarvis", "qwen3:14b", true)
	defer jarvis.Close()
	d := liveAutoDispatcher(t, anton.URL, jarvis.URL)

	done := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(`{"model":"brain","prompt":"first"}`))
		r := httptest.NewRecorder()
		d.Routes().ServeHTTP(r, req)
		done <- r.Code
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not reach Jarvis")
	}
	// Both resident; Jarvis tier is twice Anton's rate, so one
	// in-flight Jarvis request makes idle Anton no worse and the
	// incumbent wins. Before the fix the cached count was zero.
	if r := postGenerate(t, d, `{"model":"brain","prompt":"second"}`, ""); r.Code != http.StatusOK {
		t.Fatalf("second: %d %s", r.Code, r.Body.String())
	}
	if got := rec.get("Anton"); len(got) != 1 {
		t.Fatalf("second request Anton served %v, Jarvis %v", got, rec.get("Jarvis"))
	}
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("first: %d", code)
	}
	if d.inflight.get("Anton") != 0 || d.inflight.get("Jarvis") != 0 {
		t.Fatalf("reservations leaked: Anton=%d Jarvis=%d", d.inflight.get("Anton"), d.inflight.get("Jarvis"))
	}
}

func TestAdmissionEstimateUsesSharedOutputPrior(t *testing.T) {
	d := liveAutoDispatcher(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	for i := 0; i < 5; i++ {
		d.activity.add(activityEntry{Kind: "response", Backend: "Anton", Served: "qwen3:8b", EvalCount: 504})
		d.activity.add(activityEntry{Kind: "response", Backend: "Jarvis", Served: "qwen3:14b", EvalCount: 1168})
	}
	_, mode := d.modes.Current()
	if got := d.admissionEstimate(mode, "brain", "brain", "Anton", "qwen3:8b", 100, 34000); got != 1268 {
		t.Fatalf("admission estimate = %d, want 1268 (shared prior, not Anton's short history)", got)
	}
}
