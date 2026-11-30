package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Section 25 tests: engine-group config validation, and the
// ensure step against a fake group agent — first request to a
// grouped backend switches, resident requests do not, a failed
// switch fails the request loudly and the next request retries,
// and concurrent requests never run two swaps at once.

func groupConfig(t *testing.T, ollamaURL, llamaURL, agentURL string) *Config {
	t.Helper()
	cfgText := fmt.Sprintf(`
backends:
  anton:
    url: %s
    default_model: brain-model
    group: anton-gpu
    agent_url: %s
    agent_token: test-token
    agent_name: ollama
  antonllama:
    url: %s
    default_model: coder-model
    dialect: openai
    group: anton-gpu
    agent_url: %s
    agent_token: test-token
    agent_name: llama
roles:
  brain: {default: brain-model}
  coder: {default: coder-model}
default_mode: home
modes:
  home:
    default: anton
    roles: {coder: antonllama}
server:
  state_file: %s
`, ollamaURL, agentURL, llamaURL, agentURL, filepath.Join(t.TempDir(), "mode.json"))
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// fakeAgent records /switch calls and flips the fake llama
// backend's up flag the way the real agent flips the process.
type fakeAgent struct {
	mu        sync.Mutex
	calls     []string
	auth      string
	fail      atomic.Bool
	inflight  atomic.Int32
	maxFlight atomic.Int32
	llamaUp   *atomic.Bool
}

func (a *fakeAgent) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/switch" {
			http.NotFound(w, r)
			return
		}
		n := a.inflight.Add(1)
		for {
			m := a.maxFlight.Load()
			if n <= m || a.maxFlight.CompareAndSwap(m, n) {
				break
			}
		}
		defer a.inflight.Add(-1)
		var body struct {
			To string `json:"to"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.mu.Lock()
		a.calls = append(a.calls, body.To)
		a.auth = r.Header.Get("Authorization")
		a.mu.Unlock()
		if a.fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		a.llamaUp.Store(body.To == "llama")
		_ = json.NewEncoder(w).Encode(map[string]any{"engine": body.To})
	})
}

func (a *fakeAgent) callLog() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string{}, a.calls...)
}

func chatOK(w http.ResponseWriter, r *http.Request) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"content": "hi"}}},
		"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1},
	})
}

func groupDispatcher(t *testing.T) (*Dispatcher, *fakeAgent) {
	t.Helper()
	llamaUp := &atomic.Bool{}
	agent := &fakeAgent{llamaUp: llamaUp}
	agentSrv := httptest.NewServer(agent.handler())
	t.Cleanup(agentSrv.Close)

	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			_, _ = w.Write([]byte(`{"version":"test"}`))
			return
		}
		chatOK(w, r)
	}))
	t.Cleanup(ollama.Close)

	llama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			if !llamaUp.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		chatOK(w, r)
	}))
	t.Cleanup(llama.Close)

	return NewDispatcher(groupConfig(t, ollama.URL, llama.URL, agentSrv.URL)), agent
}

func chat(t *testing.T, d *Dispatcher, model string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[]}`, model)))
	rec := httptest.NewRecorder()
	d.Routes().ServeHTTP(rec, req)
	return rec.Code
}

func TestGroupEnsureSwitchesOncePerResidency(t *testing.T) {
	d, agent := groupDispatcher(t)
	if code := chat(t, d, "brain"); code != http.StatusOK {
		t.Fatalf("brain #1: got %d", code)
	}
	if got := agent.callLog(); len(got) != 1 || got[0] != "ollama" {
		t.Fatalf("after brain #1, agent calls = %v, want [ollama]", got)
	}
	if agent.auth != "Bearer test-token" {
		t.Fatalf("agent auth = %q, want the group token", agent.auth)
	}
	if code := chat(t, d, "brain"); code != http.StatusOK {
		t.Fatalf("brain #2: got %d", code)
	}
	if got := agent.callLog(); len(got) != 1 {
		t.Fatalf("resident brain must not re-switch, calls = %v", got)
	}
	if code := chat(t, d, "coder"); code != http.StatusOK {
		t.Fatalf("coder #1: got %d", code)
	}
	if got := agent.callLog(); len(got) != 2 || got[1] != "llama" {
		t.Fatalf("after coder #1, agent calls = %v, want [ollama llama]", got)
	}
	if code := chat(t, d, "coder"); code != http.StatusOK {
		t.Fatalf("coder #2: got %d", code)
	}
	if got := agent.callLog(); len(got) != 2 {
		t.Fatalf("resident coder must not re-switch, calls = %v", got)
	}
	if code := chat(t, d, "brain"); code != http.StatusOK {
		t.Fatalf("brain #3: got %d", code)
	}
	if got := agent.callLog(); len(got) != 3 || got[2] != "ollama" {
		t.Fatalf("after brain #3, agent calls = %v, want [ollama llama ollama]", got)
	}
	view := d.groupsView()
	if view["anton-gpu"].Resident != "anton" {
		t.Fatalf("settings view resident = %q, want anton", view["anton-gpu"].Resident)
	}
	if !view["anton-gpu"].LastSwap.OK {
		t.Fatalf("settings view last swap not ok: %+v", view["anton-gpu"].LastSwap)
	}
}

func TestGroupEnsureFailureIsLoudAndRetries(t *testing.T) {
	d, agent := groupDispatcher(t)
	agent.fail.Store(true)
	if code := chat(t, d, "brain"); code != http.StatusBadGateway {
		t.Fatalf("failing agent: got %d, want 502", code)
	}
	if got := d.groupsView()["anton-gpu"].Resident; got != "" {
		t.Fatalf("residency after failure = %q, want unknown", got)
	}
	agent.fail.Store(false)
	if code := chat(t, d, "brain"); code != http.StatusOK {
		t.Fatalf("retry after failure: got %d", code)
	}
	if got := agent.callLog(); len(got) != 2 {
		t.Fatalf("agent calls = %v, want the failed attempt plus the retry", got)
	}
}

func TestGroupEnsureSerializesConcurrentRequests(t *testing.T) {
	d, agent := groupDispatcher(t)
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			model := "brain"
			if i%2 == 1 {
				model = "coder"
			}
			codes[i] = chat(t, d, model)
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("request %d: got %d", i, c)
		}
	}
	if m := agent.maxFlight.Load(); m != 1 {
		t.Fatalf("agent saw %d concurrent /switch calls, want exactly 1", m)
	}
}

func TestGroupConfigValidation(t *testing.T) {
	base := func(backends string) string {
		return fmt.Sprintf(`
backends:
%s
roles:
  brain: {default: m1}
default_mode: home
modes:
  home: {default: a}
`, backends)
	}
	bad := map[string]string{
		"group of one": `
  a: {url: "http://127.0.0.1:1", default_model: "m1", group: g, agent_url: "http://127.0.0.1:2", agent_name: "ollama"}`,
		"mismatched agent_url": `
  a: {url: "http://127.0.0.1:1", default_model: "m1", group: g, agent_url: "http://127.0.0.1:2", agent_name: "ollama"}
  b: {url: "http://127.0.0.1:3", default_model: "m2", group: g, agent_url: "http://127.0.0.1:9", agent_name: "llama"}`,
		"missing agent_name": `
  a: {url: "http://127.0.0.1:1", default_model: "m1", group: g, agent_url: "http://127.0.0.1:2"}
  b: {url: "http://127.0.0.1:3", default_model: "m2", group: g, agent_url: "http://127.0.0.1:2", agent_name: "llama"}`,
		"missing agent_url": `
  a: {url: "http://127.0.0.1:1", default_model: "m1", group: g, agent_name: "ollama"}
  b: {url: "http://127.0.0.1:3", default_model: "m2", group: g, agent_url: "http://127.0.0.1:2", agent_name: "llama"}`,
	}
	for name, backends := range bad {
		if _, err := parseConfig([]byte(base(backends))); err == nil {
			t.Fatalf("%s: config loaded, want a validation error", name)
		}
	}
	good := `
  a: {url: "http://127.0.0.1:1", default_model: "m1", group: g, agent_url: "http://127.0.0.1:2", agent_token: "tok", agent_name: "ollama"}
  b: {url: "http://127.0.0.1:3", default_model: "m2", group: g, agent_url: "http://127.0.0.1:2", agent_token: "tok", agent_name: "llama"}`
	if _, err := parseConfig([]byte(base(good))); err != nil {
		t.Fatalf("valid group config rejected: %v", err)
	}
}
