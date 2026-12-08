package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Status-indication spec Part C tests (SPEC section 15.6): the
// in-flight registry's lifecycle, its state clock, the /admin/now
// response shape and admin gate, and — through the real proxy —
// that the registry observes a named-model request without ever
// touching it: queued before the first byte, generating after it,
// gone on completion and on client disconnect, with the response
// delivered byte for byte.

func TestInflightRegistryLifecycle(t *testing.T) {
	reg := newInflightRegistry()
	if got := reg.snapshot(); len(got) != 0 {
		t.Fatalf("empty registry snapshot = %d entries, want 0", len(got))
	}
	a := reg.add(inflightEntry{Requested: "brain", Role: "brain", Served: "qwen4", Backend: "Anton", Path: "/v1/chat/completions", Mode: "home", InTok: 120, OutCap: 512})
	b := reg.add(inflightEntry{Requested: "named-model", Served: "named-model", Backend: "Anton", Path: "/api/chat", Mode: "home"})
	snap := reg.snapshot()
	if len(snap) != 2 {
		t.Fatalf("snapshot = %d entries, want 2", len(snap))
	}
	if snap[0].ID != a || snap[1].ID != b {
		t.Fatalf("snapshot order = [%d %d], want insertion order [%d %d]", snap[0].ID, snap[1].ID, a, b)
	}
	if snap[0].State != inflightQueued || snap[1].State != inflightQueued {
		t.Fatalf("new entries must start queued, got %q and %q", snap[0].State, snap[1].State)
	}
	if snap[0].Requested != "brain" || snap[0].Role != "brain" || snap[0].Served != "qwen4" ||
		snap[0].Backend != "Anton" || snap[0].EstInputTokens != 120 || snap[0].EstOutputTokens != 512 {
		t.Fatalf("entry fields wrong: %+v", snap[0])
	}
	if snap[1].Role != "" || snap[1].Requested != snap[1].Served {
		t.Fatalf("named-model entry must carry no role and requested == served: %+v", snap[1])
	}
	reg.markGenerating(a)
	snap = reg.snapshot()
	if snap[0].State != inflightGenerating {
		t.Fatalf("after markGenerating state = %q, want generating", snap[0].State)
	}
	if snap[1].State != inflightQueued {
		t.Fatalf("markGenerating touched the wrong entry: %q", snap[1].State)
	}
	reg.remove(a)
	snap = reg.snapshot()
	if len(snap) != 1 || snap[0].ID != b {
		t.Fatalf("after remove snapshot = %+v, want only entry %d", snap, b)
	}
	reg.remove(a) // removing twice is a no-op, not a panic
	reg.remove(b)
	if got := reg.snapshot(); len(got) != 0 {
		t.Fatalf("drained registry snapshot = %d entries, want 0", len(got))
	}
}

func TestInflightSecondsInState(t *testing.T) {
	reg := newInflightRegistry()
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	now := base
	reg.nowFn = func() time.Time { return now }
	id := reg.add(inflightEntry{Requested: "brain", Backend: "Anton", Path: "/api/chat"})
	prev := int64(-1)
	for _, step := range []time.Duration{0, time.Second, 4 * time.Second, 30 * time.Second} {
		now = base.Add(step)
		got := reg.snapshot()[0].SecondsInState
		if want := int64(step / time.Second); got != want {
			t.Fatalf("queued seconds_in_state at +%v = %d, want %d", step, got, want)
		}
		if got < prev {
			t.Fatalf("seconds_in_state went backwards: %d after %d", got, prev)
		}
		prev = got
	}
	// The transition restarts the state clock: 35s queued, then
	// generating age counts from the first byte, not from enqueue.
	now = base.Add(35 * time.Second)
	reg.markGenerating(id)
	if got := reg.snapshot()[0].SecondsInState; got != 0 {
		t.Fatalf("seconds_in_state at transition = %d, want 0", got)
	}
	now = base.Add(35*time.Second + 7*time.Second)
	if got := reg.snapshot()[0]; got.State != inflightGenerating || got.SecondsInState != 7 {
		t.Fatalf("generating snapshot = %+v, want state generating at 7s", got)
	}
	// A repeat markGenerating must not reset the clock.
	now = base.Add(35*time.Second + 9*time.Second)
	reg.markGenerating(id)
	if got := reg.snapshot()[0].SecondsInState; got != 9 {
		t.Fatalf("repeat markGenerating reset the clock: seconds_in_state = %d, want 9", got)
	}
}

func nowTestDispatcher(t *testing.T, upURL, adminToken string) *Dispatcher {
	t.Helper()
	tokenLine := ""
	if adminToken != "" {
		tokenLine = "  admin_token: " + adminToken + "\n"
	}
	cfgText := fmt.Sprintf(`
backends:
  box:
    url: %s
    default_model: named-model
roles:
  brain:
    default: brain-model
    overrides: {box: named-model}
default_mode: home
modes:
  home:
    default: box
server:
  listen: 127.0.0.1:0
  state_file: %s
%s`, upURL, filepath.Join(t.TempDir(), "mode.json"), tokenLine)
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	return NewDispatcher(cfg)
}

func getNow(t *testing.T, url, token string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url+"/admin/now", nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode /admin/now response: %v", err)
	}
	return resp.StatusCode, body
}

func TestAdminNowEndpointShape(t *testing.T) {
	d := nowTestDispatcher(t, "http://127.0.0.1:1", "")
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()

	code, body := getNow(t, srv.URL, "")
	if code != http.StatusOK {
		t.Fatalf("GET /admin/now = %d, want 200", code)
	}
	entries, ok := body["inflight"].([]any)
	if !ok {
		t.Fatalf("response has no inflight array: %v", body)
	}
	if len(entries) != 0 {
		t.Fatalf("idle dispatcher inflight = %d entries, want 0", len(entries))
	}

	d.now.add(inflightEntry{Requested: "brain", Role: "brain", Served: "named-model", Backend: "box", Path: "/v1/chat/completions", Mode: "home", InTok: 42, OutCap: 1024})
	_, body = getNow(t, srv.URL, "")
	entries = body["inflight"].([]any)
	if len(entries) != 1 {
		t.Fatalf("inflight = %d entries, want 1", len(entries))
	}
	e := entries[0].(map[string]any)
	for key, want := range map[string]any{
		"requested": "brain", "role": "brain", "served": "named-model",
		"backend": "box", "path": "/v1/chat/completions", "mode": "home",
		"state": "queued",
	} {
		if e[key] != want {
			t.Fatalf("entry[%q] = %v, want %v (entry: %v)", key, e[key], want, e)
		}
	}
	if e["est_input_tokens"] != float64(42) || e["est_output_tokens"] != float64(1024) {
		t.Fatalf("entry size fields wrong: %v", e)
	}
	if _, ok := e["seconds_in_state"]; !ok {
		t.Fatalf("entry has no seconds_in_state: %v", e)
	}
}

func TestAdminNowAdminGate(t *testing.T) {
	d := nowTestDispatcher(t, "http://127.0.0.1:1", "sekret")
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	if code, _ := getNow(t, srv.URL, ""); code != http.StatusUnauthorized {
		t.Fatalf("no token: GET /admin/now = %d, want 401", code)
	}
	if code, _ := getNow(t, srv.URL, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: GET /admin/now = %d, want 401", code)
	}
	if code, _ := getNow(t, srv.URL, "sekret"); code != http.StatusOK {
		t.Fatalf("right token: GET /admin/now = %d, want 200", code)
	}
}

// waitForNow polls /admin/now until pred holds for the snapshot or
// the deadline passes.
func waitForNow(t *testing.T, url string, pred func([]any) bool) []any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, body := getNow(t, url, "")
		entries := body["inflight"].([]any)
		if pred(entries) {
			return entries
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, body := getNow(t, url, "")
	return body["inflight"].([]any)
}

func TestProxyInflightRegistryAndPassThrough(t *testing.T) {
	entered := make(chan struct{})
	releaseFirst := make(chan struct{})
	releaseRest := make(chan struct{})
	var onceEntered sync.Once
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // reachability probe
			w.WriteHeader(http.StatusOK)
			return
		}
		onceEntered.Do(func() { close(entered) })
		<-releaseFirst
		_, _ = io.WriteString(w, "{\"model\":\"named-model\",\"chunk\":1}\n")
		w.(http.Flusher).Flush()
		<-releaseRest
		_, _ = io.WriteString(w, "{\"model\":\"named-model\",\"chunk\":2}\n")
	}))
	defer backend.Close()

	d := nowTestDispatcher(t, backend.URL, "")
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/chat",
		strings.NewReader(`{"model":"named-model","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		body string
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			resCh <- result{err: err}
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		resCh <- result{body: string(raw), err: err}
	}()

	// Queued: the backend has the request but has not answered a
	// byte yet. The entry must show the named model untouched.
	<-entered
	entries := waitForNow(t, srv.URL, func(es []any) bool { return len(es) == 1 })
	if len(entries) != 1 {
		t.Fatalf("while backend holds the request: inflight = %d entries, want 1", len(entries))
	}
	e := entries[0].(map[string]any)
	if e["state"] != "queued" {
		t.Fatalf("state before first byte = %v, want queued", e["state"])
	}
	if e["requested"] != "named-model" || e["served"] != "named-model" {
		t.Fatalf("named model altered in registry view: requested=%v served=%v", e["requested"], e["served"])
	}
	if _, hasRole := e["role"]; hasRole {
		t.Fatalf("named-model request gained a role: %v", e)
	}

	// Generating: first chunk is out, the rest is still held.
	close(releaseFirst)
	entries = waitForNow(t, srv.URL, func(es []any) bool {
		return len(es) == 1 && es[0].(map[string]any)["state"] == "generating"
	})
	if len(entries) != 1 || entries[0].(map[string]any)["state"] != "generating" {
		t.Fatalf("after first byte: inflight = %v, want one generating entry", entries)
	}

	// Completion: the response arrives byte for byte and the
	// entry vanishes.
	close(releaseRest)
	res := <-resCh
	if res.err != nil {
		t.Fatalf("proxied request failed: %v", res.err)
	}
	want := "{\"model\":\"named-model\",\"chunk\":1}\n{\"model\":\"named-model\",\"chunk\":2}\n"
	if res.body != want {
		t.Fatalf("response body = %q, want the backend's bytes %q", res.body, want)
	}
	entries = waitForNow(t, srv.URL, func(es []any) bool { return len(es) == 0 })
	if len(entries) != 0 {
		t.Fatalf("after completion: inflight = %d entries, want 0", len(entries))
	}
	cancel()
}

func TestProxyInflightRemovedOnClientDisconnect(t *testing.T) {
	entered := make(chan struct{})
	hold := make(chan struct{})
	var once sync.Once
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		once.Do(func() { close(entered) })
		<-hold
	}))
	defer backend.Close()
	defer close(hold)

	d := nowTestDispatcher(t, backend.URL, "")
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/chat",
		strings.NewReader(`{"model":"named-model","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-entered
	entries := waitForNow(t, srv.URL, func(es []any) bool { return len(es) == 1 })
	if len(entries) != 1 {
		t.Fatalf("inflight = %d entries, want 1 while the request is held", len(entries))
	}
	cancel() // the client walks away mid-queue
	<-done
	entries = waitForNow(t, srv.URL, func(es []any) bool { return len(es) == 0 })
	if len(entries) != 0 {
		t.Fatalf("after client disconnect: inflight = %d entries, want 0", len(entries))
	}
}
