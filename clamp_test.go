package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Section 31 stage A tests: the background output clamp — the
// incident scenario as a test (a background client stating a
// 34,000-token cap, or none, against Anton's single slot), the
// class scope (interactive and named-model traffic untouched),
// the X-Priority interaction in both directions, per-role
// overrides and exemption, the clamped estimate reaching
// admission and the registry, the CLAMP log line, config
// validation, and the settings round-trip that must not drop
// the new fields (or queue_aging_sec) on a console save.

// --- unit: clamp arithmetic ---

func TestClampArithmetic(t *testing.T) {
	cases := []struct {
		name      string
		path      string
		body      string
		cap       int
		wantFired bool
		wantCap   int // effective cap value in the forwarded body (when fired)
		wantField string
	}{
		{"openai no cap inserts max_tokens", "/v1/chat/completions",
			`{"model":"m","messages":[{"role":"user","content":"hi"}]}`, 2048, true, 2048, "max_tokens"},
		{"openai high cap lowered", "/v1/chat/completions",
			`{"model":"m","max_tokens":34000,"messages":[]}`, 2048, true, 2048, "max_tokens"},
		{"openai cap at bound untouched", "/v1/chat/completions",
			`{"model":"m","max_tokens":2048,"messages":[]}`, 2048, false, 0, ""},
		{"openai cap below untouched", "/v1/chat/completions",
			`{"model":"m","max_tokens":1000,"messages":[]}`, 2048, false, 0, ""},
		{"max_completion_tokens is the field lowered", "/v1/chat/completions",
			`{"model":"m","max_completion_tokens":34000,"messages":[]}`, 2048, true, 2048, "max_completion_tokens"},
		{"ollama no cap inserts num_predict", "/api/chat",
			`{"model":"m","messages":[{"role":"user","content":"hi"}]}`, 2048, true, 2048, "num_predict"},
		{"ollama generate high num_predict lowered", "/api/generate",
			`{"model":"m","prompt":"hi","options":{"num_predict":34000}}`, 2048, true, 2048, "num_predict"},
		{"ollama num_predict below untouched", "/api/chat",
			`{"model":"m","options":{"num_predict":100}}`, 2048, false, 0, ""},
		{"custom cap honoured", "/v1/chat/completions",
			`{"model":"m","max_tokens":34000}`, 512, true, 512, "max_tokens"},
	}
	for _, tc := range cases {
		got, out := applyBackgroundClamp([]byte(tc.body), tc.path, tc.cap)
		if out.fired != tc.wantFired {
			t.Errorf("%s: fired = %v, want %v", tc.name, out.fired, tc.wantFired)
			continue
		}
		if !tc.wantFired {
			if string(got) != tc.body {
				t.Errorf("%s: unfired clamp altered the body:\ngot  %s\nwant %s", tc.name, got, tc.body)
			}
			continue
		}
		if out.cap != tc.cap {
			t.Errorf("%s: outcome cap = %d, want %d", tc.name, out.cap, tc.cap)
		}
		var body map[string]any
		if err := json.Unmarshal(got, &body); err != nil {
			t.Fatalf("%s: forwarded body is not JSON: %v", tc.name, err)
		}
		var holder map[string]any
		if tc.wantField == "num_predict" {
			holder, _ = body["options"].(map[string]any)
		} else {
			holder = body
		}
		if v, ok := capFieldValue(holder, tc.wantField); !ok || v != tc.wantCap {
			t.Errorf("%s: forwarded %s = %v (present %v), want %d", tc.name, tc.wantField, holder[tc.wantField], ok, tc.wantCap)
		}
		// The client's own statement is what the outcome reports:
		// the estimator's reading of the original body.
		_, wantClient := estimateRequestTokens([]byte(tc.body))
		if out.clientCap != wantClient {
			t.Errorf("%s: clientCap = %d, want %d", tc.name, out.clientCap, wantClient)
		}
	}
	// A clamp preserves every non-cap field semantically.
	in := `{"model":"m","temperature":0.5,"stream":true,"max_tokens":34000,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function"}]}`
	got, out := applyBackgroundClamp([]byte(in), "/v1/chat/completions", 2048)
	if !out.fired {
		t.Fatal("preservation case: clamp did not fire")
	}
	if diff := jsonFieldDiff(t, in, string(got)); len(diff) != 1 || !diff["max_tokens"] {
		t.Fatalf("preservation case: differing fields = %v, want exactly {max_tokens}", diff)
	}
	// Unparseable and empty bodies pass through untouched.
	if got, out := applyBackgroundClamp([]byte("not json"), "/v1/chat/completions", 2048); out.fired || string(got) != "not json" {
		t.Errorf("unparseable body: fired=%v body=%q, want untouched", out.fired, got)
	}
	if _, out := applyBackgroundClamp(nil, "/v1/chat/completions", 2048); out.fired {
		t.Error("empty body: clamp fired, want no fire")
	}
}

// jsonFieldDiff returns the set of top-level fields whose parsed
// values differ between two JSON bodies (a field present on one
// side only counts as differing).
func jsonFieldDiff(t *testing.T, a, b string) map[string]bool {
	t.Helper()
	var ma, mb map[string]any
	if err := json.Unmarshal([]byte(a), &ma); err != nil {
		t.Fatalf("diff: body A not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(b), &mb); err != nil {
		t.Fatalf("diff: body B not JSON: %v", err)
	}
	diff := map[string]bool{}
	for k, va := range ma {
		if vb, ok := mb[k]; !ok || !reflect.DeepEqual(va, vb) {
			diff[k] = true
		}
	}
	for k := range mb {
		if _, ok := ma[k]; !ok {
			diff[k] = true
		}
	}
	return diff
}

func bodyCapField(t *testing.T, body, field string) (int, bool) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if field == "num_predict" {
		opts, _ := m["options"].(map[string]any)
		return capFieldValue(opts, field)
	}
	return capFieldValue(m, field)
}

// --- config ---

func clampConfigText(extra string) string {
	return fmt.Sprintf(`
backends:
  box: {url: "http://127.0.0.1:1", default_model: m}
roles:
  brain: {default: m}
  coder: {default: m}
  heavy: {default: m}
default_mode: home
modes:
  home: {default: box}
server: {listen: "127.0.0.1:0", state_file: "x.json"}
%s`, extra)
}

func TestBackgroundCapConfig(t *testing.T) {
	// Defaults: omitted fields give the documented 2048 global,
	// no exemptions.
	cfg, err := parseConfig([]byte(clampConfigText("")))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.backgroundOutputCap(); got != 2048 {
		t.Fatalf("default global cap = %d, want 2048", got)
	}
	if cap, exempt := cfg.backgroundCapFor("coder"); cap != 2048 || exempt {
		t.Fatalf("unlisted role: cap=%d exempt=%v, want 2048/false", cap, exempt)
	}
	if cap, exempt := cfg.backgroundCapFor(""); cap != 2048 || exempt {
		t.Fatalf("role-less request: cap=%d exempt=%v, want 2048/false", cap, exempt)
	}
	// Overrides: listed role replaces the global, 0 exempts,
	// unlisted roles keep the global, an explicit global stands.
	cfg, err = parseConfig([]byte(clampConfigText(`
background_output_cap: 1024
background_output_caps: {coder: 4096, heavy: 0}
`)))
	if err != nil {
		t.Fatal(err)
	}
	if cap, exempt := cfg.backgroundCapFor("coder"); cap != 4096 || exempt {
		t.Fatalf("coder override: cap=%d exempt=%v, want 4096/false", cap, exempt)
	}
	if cap, exempt := cfg.backgroundCapFor("heavy"); !exempt {
		t.Fatalf("heavy zero override: cap=%d exempt=%v, want exempt", cap, exempt)
	}
	if cap, exempt := cfg.backgroundCapFor("brain"); cap != 1024 || exempt {
		t.Fatalf("unlisted role with explicit global: cap=%d exempt=%v, want 1024/false", cap, exempt)
	}
	// Invalid configurations are startup errors.
	for name, extra := range map[string]string{
		"negative global":      "background_output_cap: -1\n",
		"negative role cap":    "background_output_caps: {coder: -5}\n",
		"undefined role named": "background_output_caps: {ghost: 100}\n",
	} {
		if _, err := parseConfig([]byte(clampConfigText(extra))); err == nil || !strings.Contains(err.Error(), "background_output_cap") {
			t.Errorf("%s: err = %v, want a background_output_cap startup error", name, err)
		}
	}
}

// --- proxy: the incident and its scope ---

// clampEchoBackend is a recording echo backend with its gate
// open: every request is received, recorded, and echoed at once.
func clampEchoBackend(t *testing.T) *gatedBackend {
	t.Helper()
	b := newGatedBackend()
	b.open()
	t.Cleanup(b.srv.Close)
	return b
}

func clampPost(t *testing.T, url, body string, headers map[string]string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s: status %d, body %s", url, resp.StatusCode, raw)
	}
	return string(raw)
}

func clampDispatcher(t *testing.T, upURL string, maxContext int, extra string) (*Dispatcher, string) {
	t.Helper()
	d := priorityTestDispatcher(t, upURL, maxContext, extra)
	srv := httptest.NewServer(d.Routes())
	t.Cleanup(srv.Close)
	return d, srv.URL
}

func TestProxyClampBackgroundCaps(t *testing.T) {
	backend := clampEchoBackend(t)
	_, base := clampDispatcher(t, backend.srv.URL, 0, "")

	// The incident: a background (coder) client stating 34,000.
	sent := `{"model":"coder","max_tokens":34000,"messages":[{"role":"user","content":"write the report"}]}`
	clampPost(t, base+"/v1/chat/completions", sent, nil)
	got := backend.body(0)
	if v, ok := bodyCapField(t, got, "max_tokens"); !ok || v != 2048 {
		t.Fatalf("coder 34000: upstream max_tokens = %d (present %v), want 2048\nbody: %s", v, ok, got)
	}
	if diff := jsonFieldDiff(t, sent, got); len(diff) != 2 || !diff["model"] || !diff["max_tokens"] {
		t.Fatalf("coder 34000: differing fields = %v, want exactly {model, max_tokens} (model is the pre-existing role rewrite)", diff)
	}

	// Background with no cap at all: the cap is inserted.
	sent = `{"model":"coder","messages":[{"role":"user","content":"write the report"}]}`
	clampPost(t, base+"/v1/chat/completions", sent, nil)
	got = backend.body(1)
	if v, ok := bodyCapField(t, got, "max_tokens"); !ok || v != 2048 {
		t.Fatalf("coder no cap: upstream max_tokens = %d (present %v), want inserted 2048\nbody: %s", v, ok, got)
	}

	// Background under the cap: the client's own bound stands.
	sent = `{"model":"coder","max_tokens":1000,"messages":[{"role":"user","content":"short one"}]}`
	clampPost(t, base+"/v1/chat/completions", sent, nil)
	got = backend.body(2)
	if v, ok := bodyCapField(t, got, "max_tokens"); !ok || v != 1000 {
		t.Fatalf("coder 1000: upstream max_tokens = %d, want the client's 1000 untouched", v)
	}
	if diff := jsonFieldDiff(t, sent, got); len(diff) != 1 || !diff["model"] {
		t.Fatalf("coder 1000: differing fields = %v, want exactly {model}", diff)
	}
}

func TestProxyClampOllamaDialect(t *testing.T) {
	backend := clampEchoBackend(t)
	_, base := clampDispatcher(t, backend.srv.URL, 0, "")

	// No cap on the Ollama chat path: num_predict is inserted
	// inside options.
	sent := `{"model":"coder","messages":[{"role":"user","content":"report"}]}`
	clampPost(t, base+"/api/chat", sent, nil)
	if v, ok := bodyCapField(t, backend.body(0), "num_predict"); !ok || v != 2048 {
		t.Fatalf("coder /api/chat no cap: upstream num_predict = %d (present %v), want inserted 2048\nbody: %s", v, ok, backend.body(0))
	}
	// A stated num_predict above the cap is lowered.
	sent = `{"model":"coder","prompt":"report","options":{"num_predict":34000,"temperature":0.5}}`
	clampPost(t, base+"/api/generate", sent, nil)
	got := backend.body(1)
	if v, ok := bodyCapField(t, got, "num_predict"); !ok || v != 2048 {
		t.Fatalf("coder /api/generate 34000: upstream num_predict = %d, want 2048", v)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatal(err)
	}
	if opts := m["options"].(map[string]any); opts["temperature"] != 0.5 {
		t.Fatalf("clamp disturbed a non-cap option: options = %v", opts)
	}
}

func TestProxyClampNeverTouchesInteractiveOrNamed(t *testing.T) {
	backend := clampEchoBackend(t)
	_, base := clampDispatcher(t, backend.srv.URL, 0, "")

	// Interactive (brain) stating 34,000: the cap stands; the
	// only difference upstream is the pre-existing role rewrite.
	sent := `{"model":"brain","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`
	clampPost(t, base+"/v1/chat/completions", sent, nil)
	got := backend.body(0)
	if v, ok := bodyCapField(t, got, "max_tokens"); !ok || v != 34000 {
		t.Fatalf("brain 34000: upstream max_tokens = %d, want 34000 untouched", v)
	}
	if diff := jsonFieldDiff(t, sent, got); len(diff) != 1 || !diff["model"] {
		t.Fatalf("brain 34000: differing fields = %v, want exactly {model}", diff)
	}
	// Interactive with no cap: nothing is inserted for it either.
	sent = `{"model":"brain","messages":[{"role":"user","content":"hi"}]}`
	clampPost(t, base+"/v1/chat/completions", sent, nil)
	got = backend.body(1)
	if _, ok := bodyCapField(t, got, "max_tokens"); ok {
		t.Fatalf("brain no cap: a cap field was inserted upstream:\n%s", got)
	}
	if diff := jsonFieldDiff(t, sent, got); len(diff) != 1 || !diff["model"] {
		t.Fatalf("brain no cap: differing fields = %v, want exactly {model}", diff)
	}
	// A named model (normal class) is byte-identical end to end.
	sent = `{"model":"named-model","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`
	clampPost(t, base+"/v1/chat/completions", sent, nil)
	if got := backend.body(2); got != sent {
		t.Fatalf("named model: upstream body altered:\ngot  %s\nwant %s", got, sent)
	}
	// Utility is normal class (section 31 D6): never clamped.
	sent = `{"model":"utility","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`
	clampPost(t, base+"/v1/chat/completions", sent, nil)
	if v, ok := bodyCapField(t, backend.body(3), "max_tokens"); !ok || v != 34000 {
		t.Fatalf("utility 34000: upstream max_tokens = %d, want 34000 untouched", v)
	}
}

func TestProxyClampHeaderBothDirections(t *testing.T) {
	backend := clampEchoBackend(t)
	_, base := clampDispatcher(t, backend.srv.URL, 0, "")

	// X-Priority: interactive exempts a background role — class
	// is class, for the queue and the clamp alike.
	sent := `{"model":"coder","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`
	clampPost(t, base+"/v1/chat/completions", sent, map[string]string{"X-Priority": "interactive"})
	got := backend.body(0)
	if v, ok := bodyCapField(t, got, "max_tokens"); !ok || v != 34000 {
		t.Fatalf("coder raised to interactive: upstream max_tokens = %d, want 34000 untouched", v)
	}
	// X-Priority: background subjects a named-model request to
	// the clamp — and the model itself is never touched.
	named := `{"model":"named-model","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`
	clampPost(t, base+"/v1/chat/completions", named, map[string]string{"X-Priority": "background"})
	got = backend.body(1)
	if v, ok := bodyCapField(t, got, "max_tokens"); !ok || v != 2048 {
		t.Fatalf("named lowered to background: upstream max_tokens = %d, want 2048", v)
	}
	if diff := jsonFieldDiff(t, named, got); len(diff) != 1 || !diff["max_tokens"] {
		t.Fatalf("named lowered to background: differing fields = %v, want exactly {max_tokens} — the model is never rewritten", diff)
	}
}

func TestProxyClampRoleOverrides(t *testing.T) {
	backend := clampEchoBackend(t)
	_, base := clampDispatcher(t, backend.srv.URL, 0, "background_output_caps: {coder: 4096}\n")
	sent := `{"model":"coder","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`
	clampPost(t, base+"/v1/chat/completions", sent, nil)
	if v, ok := bodyCapField(t, backend.body(0), "max_tokens"); !ok || v != 4096 {
		t.Fatalf("coder with 4096 override: upstream max_tokens = %d, want 4096", v)
	}
	// An unlisted background role keeps the global cap.
	sent = `{"model":"heavy","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`
	clampPost(t, base+"/v1/chat/completions", sent, nil)
	if v, ok := bodyCapField(t, backend.body(1), "max_tokens"); !ok || v != 2048 {
		t.Fatalf("heavy unlisted: upstream max_tokens = %d, want the global 2048", v)
	}

	// A role override of 0 exempts the role outright.
	backend2 := clampEchoBackend(t)
	_, base2 := clampDispatcher(t, backend2.srv.URL, 0, "background_output_caps: {coder: 0}\n")
	sent = `{"model":"coder","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`
	clampPost(t, base2+"/v1/chat/completions", sent, nil)
	got := backend2.body(0)
	if v, ok := bodyCapField(t, got, "max_tokens"); !ok || v != 34000 {
		t.Fatalf("coder exempt (override 0): upstream max_tokens = %d, want 34000 untouched", v)
	}
	if diff := jsonFieldDiff(t, sent, got); len(diff) != 1 || !diff["model"] {
		t.Fatalf("coder exempt: differing fields = %v, want exactly {model}", diff)
	}

	// An explicit global replaces the default.
	backend3 := clampEchoBackend(t)
	_, base3 := clampDispatcher(t, backend3.srv.URL, 0, "background_output_cap: 512\n")
	clampPost(t, base3+"/v1/chat/completions", sent, nil)
	if v, ok := bodyCapField(t, backend3.body(0), "max_tokens"); !ok || v != 512 {
		t.Fatalf("global 512: upstream max_tokens = %d, want 512", v)
	}
}

func TestProxyClampNonGenerationPath(t *testing.T) {
	backend := clampEchoBackend(t)
	_, base := clampDispatcher(t, backend.srv.URL, 0, "")
	// Even a background-class request is never clamped off the
	// generation paths: embeddings have no generation to bound.
	sent := `{"model":"named-model","max_tokens":34000,"input":"embed me"}`
	clampPost(t, base+"/v1/embeddings", sent, map[string]string{"X-Priority": "background"})
	if got := backend.body(0); got != sent {
		t.Fatalf("embeddings: upstream body altered:\ngot  %s\nwant %s", got, sent)
	}
}

func TestProxyClampEstimateAndRegistry(t *testing.T) {
	backend := newGatedBackend()
	defer backend.srv.Close()
	defer backend.open()

	// A budgeted backend: admission prices the request, and the
	// registry entry is observable while the request is held.
	d, base := clampDispatcher(t, backend.srv.URL, 100000, "")
	sent := `{"model":"coder","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`
	ch := postAsync(base+"/v1/chat/completions", context.Background(), sent)
	waitForCond(t, "clamped request at backend", func() bool { return backend.received() == 1 })
	snap := d.now.snapshot()
	if len(snap) != 1 {
		t.Fatalf("registry = %d entries, want 1", len(snap))
	}
	v := snap[0]
	if !v.Clamped {
		t.Fatal("registry entry not marked clamped")
	}
	if v.EstOutputTokens != 2048 {
		t.Fatalf("registry est_output_tokens = %d, want the clamped 2048 (not the client's 34000)", v.EstOutputTokens)
	}
	// No output history: the admission reservation is input +
	// min(no prior, clamped cap) = 0 + 2048 for this body.
	if v.EstTokens != 2048 {
		t.Fatalf("registry est_tokens = %d, want 2048 — admission priced the clamped cap", v.EstTokens)
	}
	if v.PriorityClass != "background" {
		t.Fatalf("registry class = %q, want background", v.PriorityClass)
	}
	backend.open()
	awaitProxy(t, ch, "clamped coder request")
	if got := d.inflight.charged("box"); got != 0 {
		t.Fatalf("in-flight tokens after completion = %d, want 0 (charge released)", got)
	}
}

func TestClampLogLine(t *testing.T) {
	backend := clampEchoBackend(t)
	d, _ := clampDispatcher(t, backend.srv.URL, 0, "")

	out := captureStdout(t, func() {
		// An interactive request first: no CLAMP line for it.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"brain","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`))
		d.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("brain request: status %d", rec.Code)
		}
		// Then the incident shape: exactly one CLAMP line.
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"coder","max_tokens":34000,"messages":[{"role":"user","content":"hi"}]}`))
		d.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("coder request: status %d", rec.Code)
		}
	})
	if n := strings.Count(out, "CLAMP "); n != 1 {
		t.Fatalf("CLAMP lines = %d, want exactly 1\noutput:\n%s", n, out)
	}
	want := "CLAMP backend=box model=coder class=background cap=2048 client_cap=34000"
	if !strings.Contains(out, want) {
		t.Fatalf("log missing %q\noutput:\n%s", want, out)
	}
}

// captureStdout runs fn with os.Stdout redirected to a pipe and
// returns everything written. The dispatcher's logf writes to
// stdout (fmt.Printf), so this is where a log line is asserted.
// Tests in this package do not run in parallel.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = old
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// --- settings round-trip ---

func TestSettingsRoundTripPreservesClampFields(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "dispatcher.yaml")
	cfgText := fmt.Sprintf(`
backends:
  box: {url: "http://127.0.0.1:1", default_model: m}
roles:
  brain: {default: m}
  coder: {default: m}
  heavy: {default: m}
default_mode: home
modes:
  home: {default: box}
queue_aging_sec: 42
background_output_cap: 1024
background_output_caps: {coder: 0, heavy: 8192}
server:
  listen: 127.0.0.1:0
  state_file: %s
  admin_token: sekrit
`, filepath.Join(dir, "mode.json"))
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(cfg)
	d.cfgPath = cfgPath
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o644); err != nil {
		t.Fatal(err)
	}
	// GET the settings as the console would, PUT them straight
	// back: the save must not silently drop queue_aging_sec or
	// the section 31 fields.
	rec := doReq(t, d, "GET", "/admin/settings", "sekrit", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET settings: got %d (%s)", rec.Code, rec.Body.String())
	}
	var got struct {
		Settings settingsDoc `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Settings.QueueAgingSec != 42 || got.Settings.BackgroundOutputCap != 1024 ||
		got.Settings.BackgroundOutputCaps["coder"] != 0 || got.Settings.BackgroundOutputCaps["heavy"] != 8192 {
		t.Fatalf("settings doc dropped tuning fields: %+v", got.Settings)
	}
	body, _ := json.Marshal(map[string]any{"settings": got.Settings, "renames": map[string]string{}})
	rec = doReq(t, d, "PUT", "/admin/settings", "sekrit", string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings: got %d (%s)", rec.Code, rec.Body.String())
	}
	saved, err := d.loadSavedConfig()
	if err != nil {
		t.Fatal(err)
	}
	if saved.QueueAgingSec != 42 {
		t.Fatalf("saved queue_aging_sec = %d, want 42 (a console save must not drop it)", saved.QueueAgingSec)
	}
	if saved.BackgroundOutputCap != 1024 {
		t.Fatalf("saved background_output_cap = %d, want 1024", saved.BackgroundOutputCap)
	}
	if saved.BackgroundOutputCaps["coder"] != 0 || saved.BackgroundOutputCaps["heavy"] != 8192 || len(saved.BackgroundOutputCaps) != 2 {
		t.Fatalf("saved background_output_caps = %v, want {coder: 0, heavy: 8192}", saved.BackgroundOutputCaps)
	}
}
