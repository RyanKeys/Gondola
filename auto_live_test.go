package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Section 26.10 tests: LIVE steering. The pure tests drive
// liveAutoDecision + decisionFromAuto with the auto mode's default
// as the anti-flap incumbent; the httptest tests run real requests
// through a dispatcher whose current mode is the auto mode and
// observe which backend actually serves.

func liveSteer(t *testing.T, c *Config, model, role string, estOut int, sig map[string]backendSignals, priors ...map[string]int) (autoDecision, Decision, bool) {
	t.Helper()
	mode := c.Modes["auto"]
	fallback, err := c.Resolve(model, "", mode)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", model, err)
	}
	var priorMap map[string]int
	if len(priors) > 0 {
		priorMap = priors[0]
	}
	dec := c.liveAutoDecision(mode, model, role, estOut, priorMap, sig)
	final, steered := decisionFromAuto(dec, fallback, model)
	return dec, final, steered
}

func TestSteerLightRoleToAntonWhenBothIdle(t *testing.T) {
	c := autoTestConfig(t)
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3:8b": 6 << 30}), // resident: 512/25 = 20.5s
		"Jarvis": sigUp(nil),                                   // cold: 30 + 512/50 = 40.2s
	}
	_, final, _ := liveSteer(t, c, "brain", "brain", 512, sig)
	if final.Backend != "Anton" || final.ServedModel != "qwen3:8b" {
		t.Fatalf("light role, both idle: steered to %s/%s, want Anton/qwen3:8b", final.Backend, final.ServedModel)
	}
}

func TestSteerHeavyRoleToJarvisWhenAntonBusy(t *testing.T) {
	c := autoTestConfig(t)
	anton := sigUp(map[string]int64{"qwen3-coder:30b": 7 << 30})
	anton.InFlight = 2
	anton.TPS["qwen3-coder:30b"] = 20 // queue 2x50 + gen 50 = 150s
	sig := map[string]backendSignals{
		"Anton":  anton,
		"Jarvis": sigUp(nil), // cold 30 + gen 1000/50 = 50s
	}
	_, final, steered := liveSteer(t, c, "heavy", "heavy", 1000, sig)
	if final.Backend != "Jarvis" || final.ServedModel != "qwen3-coder:30b" {
		t.Fatalf("heavy role, Anton busy: steered to %s/%s, want Jarvis/qwen3-coder:30b", final.Backend, final.ServedModel)
	}
	if !steered {
		t.Error("routing to Jarvis should be reported as steered")
	}
}

func TestSteerResidentShortRequestStaysOnResidentBackend(t *testing.T) {
	c := autoTestConfig(t)
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3:8b": 6 << 30}), // resident: 100/25 = 4s
		"Jarvis": sigUp(nil),                                   // cold: 30 + 100/50 = 32s
	}
	_, final, _ := liveSteer(t, c, "brain", "brain", 100, sig)
	if final.Backend != "Anton" {
		t.Fatalf("short request: steered to %s, want Anton (resident beats cold)", final.Backend)
	}
}

func TestSteerLightRoleNeverWakesDownJarvis(t *testing.T) {
	c := autoTestConfig(t)
	down := backendSignals{Up: false, Resident: map[string]int64{}, TPS: map[string]float64{}}
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3:8b": 6 << 30}),
		"Jarvis": down, // has a MAC, but brain is a light role
	}
	dec, final, _ := liveSteer(t, c, "brain", "brain", 512, sig)
	if final.Backend != "Anton" {
		t.Fatalf("light role with Jarvis asleep: steered to %s, want Anton", final.Backend)
	}
	for _, cand := range dec.Candidates {
		if cand.Backend == "Jarvis" && !strings.Contains(cand.Excluded, "may not wake") {
			t.Errorf("Jarvis should be excluded by the wake guardrail, got %+v", cand)
		}
	}
	// A heavy role MAY wake the same sleeping backend: with Anton
	// down (no MAC, so excluded) Jarvis is the only candidate.
	sig["Anton"] = down
	dec, final, _ = liveSteer(t, c, "heavy", "heavy", 512, sig)
	if final.Backend != "Jarvis" {
		t.Fatalf("heavy role with Anton down: steered to %s, want Jarvis (wake allowed)", final.Backend)
	}
	for _, cand := range dec.Candidates {
		if cand.Backend == "Jarvis" && cand.WakeSec != defaultWakePenaltySec {
			t.Errorf("Jarvis candidate wake term = %.1f, want the wake penalty %.1f", cand.WakeSec, defaultWakePenaltySec)
		}
	}
	_ = dec
}

func TestSteerExplicitModelNeverSubstituted(t *testing.T) {
	c := autoTestConfig(t)
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3:8b": 6 << 30}),
		"Jarvis": sigUp(map[string]int64{"qwen3:14b": 9 << 30}),
	}
	// qwen3:8b: evidence on Anton only. The exact model must be
	// served, by Anton, unrewritten.
	_, final, _ := liveSteer(t, c, "qwen3:8b", "", 200, sig)
	if final.Backend != "Anton" || final.ServedModel != "qwen3:8b" || final.Rewritten {
		t.Fatalf("explicit qwen3:8b: got %+v, want Anton serving the exact model, unrewritten", final)
	}
	// qwen3:14b: evidence on Jarvis only (its default, a role
	// override, and resident there).
	_, final, _ = liveSteer(t, c, "qwen3:14b", "", 200, sig)
	if final.Backend != "Jarvis" || final.ServedModel != "qwen3:14b" || final.Rewritten {
		t.Fatalf("explicit qwen3:14b: got %+v, want Jarvis serving the exact model, unrewritten", final)
	}
	// A model no backend has evidence for: the policy declines and
	// the normal Resolve outcome stands, model untouched.
	dec, final, steered := liveSteer(t, c, "vendor/unknown:7b", "", 200, sig)
	if !dec.KeepActual || steered {
		t.Fatalf("unknown explicit model: KeepActual=%v steered=%v, want the policy to decline", dec.KeepActual, steered)
	}
	if final.ServedModel != "vendor/unknown:7b" {
		t.Fatalf("unknown explicit model: served %q, want the exact requested model (pass-through)", final.ServedModel)
	}
}

func TestSteerAntiFlapNearTieKeepsModeDefault(t *testing.T) {
	c := autoTestConfig(t)
	anton := sigUp(map[string]int64{"qwen3:8b": 6 << 30})
	anton.TPS["qwen3:8b"] = 500
	jarvis := sigUp(map[string]int64{"qwen3:14b": 9 << 30})
	jarvis.TPS["qwen3:14b"] = 510 // raw winner by ~2%, inside the 20% margin
	sig := map[string]backendSignals{"Anton": anton, "Jarvis": jarvis}
	dec, final, _ := liveSteer(t, c, "brain", "brain", 512, sig)
	if !dec.AntiFlap || final.Backend != "Anton" {
		t.Fatalf("near tie: antiFlap=%v steered to %s, want anti-flap keeping the default Anton", dec.AntiFlap, final.Backend)
	}
	// The incumbent is the mode's DEFAULT, not the Resolve outcome:
	// give the auto mode a role override pointing brain at Jarvis —
	// Resolve would go to Jarvis, but anti-flap still keeps Anton,
	// and that counts as steered (the policy overruled Resolve).
	mode := c.Modes["auto"]
	mode.Roles = map[string]string{"brain": "Jarvis"}
	c.Modes["auto"] = mode
	dec, final, steered := liveSteer(t, c, "brain", "brain", 512, sig)
	if !dec.AntiFlap || final.Backend != "Anton" || !steered {
		t.Fatalf("near tie with a Resolve override: antiFlap=%v final=%s steered=%v, want anti-flap keeping Anton, counted as steered",
			dec.AntiFlap, final.Backend, steered)
	}
}

func groupedAutoConfig(t *testing.T) *Config {
	t.Helper()
	c := autoTestConfig(t)
	a := c.Backends["Anton"]
	a.Group, a.AgentURL, a.AgentName = "anton-gpu", "http://127.0.0.1:9", "ollama"
	c.Backends["Anton"] = a
	c.Backends["AntonLlama"] = BackendCfg{
		URL: "http://127.0.0.1:3", DefaultModel: "qwen3-coder:30b", Dialect: "openai",
		Group: "anton-gpu", AgentURL: "http://127.0.0.1:9", AgentName: "llama", Tier: "light",
	}
	j := c.Backends["Jarvis"]
	j.MAC = "" // a down Jarvis with no MAC is simply not a candidate
	c.Backends["Jarvis"] = j
	if err := c.validate(); err != nil {
		t.Fatalf("grouped auto config invalid: %v", err)
	}
	return c
}

func TestSteerGroupedCandidatePaysSwap(t *testing.T) {
	c := groupedAutoConfig(t)
	anton := sigUp(nil)
	anton.GroupResident = "Anton"
	anton.InFlight = 3
	anton.TPS["qwen3-coder:30b"] = 10 // queue 3x30 + cold 30 + gen 30 = 150s
	llama := backendSignals{Up: false, Resident: map[string]int64{}, TPS: map[string]float64{}, GroupResident: "Anton"}
	sig := map[string]backendSignals{
		"Anton":      anton,
		"AntonLlama": llama,
		"Jarvis":     {Up: false, Resident: map[string]int64{}, TPS: map[string]float64{}},
	}
	dec, final, steered := liveSteer(t, c, "coder", "coder", 300, sig)
	if final.Backend != "AntonLlama" || !steered {
		t.Fatalf("grouped steer: final=%s steered=%v, want AntonLlama steered; candidates %+v", final.Backend, steered, dec.Candidates)
	}
	for _, cand := range dec.Candidates {
		if cand.Backend == "AntonLlama" && cand.ColdSec != defaultSwapPenaltySec {
			t.Errorf("grouped candidate cold term = %.1f, want the swap penalty %.1f", cand.ColdSec, defaultSwapPenaltySec)
		}
	}
}

func TestSteerModelLessRequest(t *testing.T) {
	c := autoTestConfig(t)
	jarvis := sigUp(map[string]int64{"qwen3:14b": 9 << 30})
	jarvis.TPS["qwen3:14b"] = 200 // resident and measured fast: 512/200 = 2.6s
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3:8b": 6 << 30}), // resident: 512/25 = 20.5s
		"Jarvis": jarvis,
	}
	_, final, steered := liveSteer(t, c, "", "", 512, sig)
	if final.Backend != "Jarvis" || final.ServedModel != "qwen3:14b" || !final.Rewritten || !steered {
		t.Fatalf("model-less: got %+v steered=%v, want Jarvis serving its default model", final, steered)
	}
}

func TestFormatAutoLine(t *testing.T) {
	c := autoTestConfig(t)
	anton := sigUp(map[string]int64{"qwen3-coder:30b": 7 << 30})
	anton.InFlight = 2
	anton.TPS["qwen3-coder:30b"] = 20
	sig := map[string]backendSignals{"Anton": anton, "Jarvis": sigUp(nil)}
	mode := c.Modes["auto"]
	fallback, _ := c.Resolve("heavy", "", mode)
	dec := c.liveAutoDecision(mode, "heavy", "heavy", 1000, nil, sig)
	final, steered := decisionFromAuto(dec, fallback, "heavy")
	req := autoRequest{Requested: "heavy", Role: "heavy"}
	line, activity := formatAuto("auto", req, dec, final, steered)
	for _, want := range []string{"AUTO mode=auto", "model=heavy", "chose=Jarvis/qwen3-coder:30b", "steered=true", "factor=", "candidates=["} {
		if !strings.Contains(line, want) {
			t.Errorf("AUTO line missing %q:\n%s", want, line)
		}
	}
	if !strings.Contains(activity, "auto: steered to Jarvis/qwen3-coder:30b") {
		t.Errorf("activity auto text unexpected: %q", activity)
	}
	t.Logf("example AUTO line: %s", line)
}

func TestAutoModeSummaryIsHonest(t *testing.T) {
	c := autoTestConfig(t)
	info := describeMode(c, "auto")
	if strings.Contains(info.Summary, "serves all unassigned traffic") {
		t.Fatalf("auto summary must not claim fixed assignment: %q", info.Summary)
	}
	for _, want := range []string{"auto policy", "per request", "Anton", "fallback default", "woken only for coder, heavy"} {
		if !strings.Contains(info.Summary, want) {
			t.Errorf("auto summary missing %q:\n%s", want, info.Summary)
		}
	}
}

func TestAutoPolicyRejectsPinDefaultModel(t *testing.T) {
	bad := `
backends:
  primary: {url: "http://127.0.0.1:11434", default_model: "m1"}
roles:
  brain: m1
default_mode: home
modes:
  home: {default: primary}
  auto: {default: primary, policy: auto, pin_default_model: true}
`
	if _, err := parseConfig([]byte(bad)); err == nil {
		t.Fatal("policy auto + pin_default_model should be a config error")
	}
}

// --- live httptest steering ---

type servedRecorder struct {
	mu     sync.Mutex
	served map[string][]string
}

func (r *servedRecorder) add(backend, model string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.served[backend] = append(r.served[backend], model)
}

func (r *servedRecorder) get(backend string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.served[backend]...)
}

// autoBackend is a fake Ollama backend: /api/ps reports the given
// resident models, everything else records the served model.
func autoBackend(rec *servedRecorder, name string, resident map[string]int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/version":
			_, _ = w.Write([]byte(`{"version":"0"}`))
		case "/api/ps":
			models := []map[string]any{}
			for m, sz := range resident {
				models = append(models, map[string]any{"name": m, "size_vram": sz})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
		default:
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &body)
			rec.add(name, body.Model)
			_, _ = w.Write([]byte(`{"model":"` + body.Model + `","response":"ok","eval_count":10,"eval_duration":1000000000}`))
		}
	}))
}

func liveAutoDispatcher(t *testing.T, antonURL, jarvisURL string) *Dispatcher {
	t.Helper()
	cfgText := `
backends:
  Anton: {url: "` + antonURL + `", default_model: "qwen3:8b", vram_gb: 8, tier: light}
  Jarvis: {url: "` + jarvisURL + `", default_model: "qwen3:14b", vram_gb: 12, tier: heavy, mac: "AA:BB:CC:DD:EE:FF"}
roles:
  brain: {default: "qwen3:8b", overrides: {Jarvis: "qwen3:14b"}}
  coder: "qwen3-coder:30b"
  heavy: "qwen3-coder:30b"
  utility: "qwen3:4b-instruct"
default_mode: auto
modes:
  home: {default: Anton}
  auto:
    default: Anton
    wake: true
    policy: auto
    auto: {wake_for_roles: [coder, heavy]}
server:
  state_file: "` + filepath.Join(t.TempDir(), "mode.json") + `"
`
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	return NewDispatcher(cfg)
}

func postGenerate(t *testing.T, d *Dispatcher, body, header string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(body))
	if header != "" {
		req.Header.Set("X-Backend", header)
	}
	rec := httptest.NewRecorder()
	d.Routes().ServeHTTP(rec, req)
	return rec
}

func TestAutoModeSteersLive(t *testing.T) {
	rec := &servedRecorder{served: map[string][]string{}}
	anton := autoBackend(rec, "Anton", map[string]int64{"qwen3:8b": 6 << 30})
	defer anton.Close()
	jarvis := autoBackend(rec, "Jarvis", map[string]int64{"qwen3-coder:30b": 10 << 30})
	defer jarvis.Close()
	d := liveAutoDispatcher(t, anton.URL, jarvis.URL)

	// brain: resident on Anton (20.5s) vs cold on Jarvis (40.2s).
	if r := postGenerate(t, d, `{"model":"brain","prompt":"hi"}`, ""); r.Code != http.StatusOK {
		t.Fatalf("brain: status %d body %s", r.Code, r.Body.String())
	}
	if got := rec.get("Anton"); len(got) != 1 || got[0] != "qwen3:8b" {
		t.Fatalf("brain: Anton served %v, want [qwen3:8b]", got)
	}
	// coder: cold on Anton (50.5s) vs resident on Jarvis (10.2s) —
	// the policy steers it to Jarvis, serving the role's model.
	if r := postGenerate(t, d, `{"model":"coder","prompt":"hi"}`, ""); r.Code != http.StatusOK {
		t.Fatalf("coder: status %d body %s", r.Code, r.Body.String())
	}
	if got := rec.get("Jarvis"); len(got) != 1 || got[0] != "qwen3-coder:30b" {
		t.Fatalf("coder: Jarvis served %v, want [qwen3-coder:30b]", got)
	}
	// The steered route's activity entry carries the auto reason.
	found := false
	for _, e := range d.activity.recent(50) {
		if e.Kind == "route" && e.Backend == "Jarvis" && strings.Contains(e.Shadow, "auto: steered to Jarvis/qwen3-coder:30b") {
			found = true
		}
	}
	if !found {
		t.Error("no activity entry carries the auto steering reason")
	}
}

func TestAutoModeHeaderPinUnsteered(t *testing.T) {
	rec := &servedRecorder{served: map[string][]string{}}
	anton := autoBackend(rec, "Anton", map[string]int64{"qwen3:8b": 6 << 30})
	defer anton.Close()
	jarvis := autoBackend(rec, "Jarvis", map[string]int64{"qwen3-coder:30b": 10 << 30})
	defer jarvis.Close()
	d := liveAutoDispatcher(t, anton.URL, jarvis.URL)

	// Explicit model + pin: the scorer has evidence for qwen3:8b
	// only on Anton and would steer there, but the pin is an order
	// (section 6 step 2) — Jarvis serves the exact model and the
	// policy does not touch the route.
	if r := postGenerate(t, d, `{"model":"qwen3:8b","prompt":"hi"}`, "Jarvis"); r.Code != http.StatusOK {
		t.Fatalf("pinned explicit: status %d body %s", r.Code, r.Body.String())
	}
	if got := rec.get("Jarvis"); len(got) != 1 || got[0] != "qwen3:8b" {
		t.Fatalf("pinned explicit: Jarvis served %v, want [qwen3:8b]", got)
	}
	if got := rec.get("Anton"); len(got) != 0 {
		t.Fatalf("pinned explicit: Anton served %v, want nothing", got)
	}

	// Role + pin: section 6 resolves role names before the header,
	// exactly as in v0.11.0 — the route is Anton's, and steering
	// leaves it alone too.
	if r := postGenerate(t, d, `{"model":"brain","prompt":"hi"}`, "Jarvis"); r.Code != http.StatusOK {
		t.Fatalf("pinned role: status %d body %s", r.Code, r.Body.String())
	}
	if got := rec.get("Anton"); len(got) != 1 || got[0] != "qwen3:8b" {
		t.Fatalf("pinned role: Anton served %v, want [qwen3:8b] (role resolution precedes the header)", got)
	}
}

// TestAutoSteersIntoGroupedBackend runs a coder request in auto
// mode where the only eligible candidate is a grouped openai
// backend: steering must flow through the section 25 ensure/swap
// (the fake agent records the switch), and when the agent fails,
// the request fails loudly at the swap with no fallback.
func TestAutoSteersIntoGroupedBackend(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close() // a down backend

	var mu sync.Mutex
	var agentCalls []string
	agentFail := false
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			To string `json:"to"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		agentCalls = append(agentCalls, body.To)
		fail := agentFail
		mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer agent.Close()

	llamaChats := 0
	llama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/chat/completions":
			mu.Lock()
			llamaChats++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"completion_tokens":5}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer llama.Close()

	build := func() *Dispatcher {
		cfgText := `
backends:
  Anton:
    url: "` + deadURL + `"
    default_model: "qwen3:8b"
    group: anton-gpu
    agent_url: "` + agent.URL + `"
    agent_name: ollama
  AntonLlama:
    url: "` + llama.URL + `"
    default_model: "qwen3-coder:30b"
    dialect: openai
    group: anton-gpu
    agent_url: "` + agent.URL + `"
    agent_name: llama
  Jarvis:
    url: "` + deadURL + `"
    default_model: "qwen3:14b"
roles:
  brain: "qwen3:8b"
  coder: "qwen3-coder:30b"
default_mode: auto
modes:
  auto:
    default: Anton
    wake: true
    policy: auto
    auto: {wake_for_roles: [coder]}
server:
  state_file: "` + filepath.Join(t.TempDir(), "mode.json") + `"
`
		cfg, err := parseConfig([]byte(cfgText))
		if err != nil {
			t.Fatal(err)
		}
		return NewDispatcher(cfg)
	}

	d := build()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"coder","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	d.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("grouped steer: status %d body %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	calls := append([]string{}, agentCalls...)
	chats := llamaChats
	mu.Unlock()
	if len(calls) != 1 || calls[0] != "llama" {
		t.Fatalf("agent switch calls = %v, want exactly [llama]", calls)
	}
	if chats != 1 {
		t.Fatalf("llama backend chats = %d, want 1", chats)
	}

	// Agent failure: the swap fails, the request 502s, and nothing
	// is served by any backend — no silent fallback.
	mu.Lock()
	agentFail = true
	agentCalls = nil
	llamaChats = 0
	mu.Unlock()
	d2 := build()
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"coder","messages":[{"role":"user","content":"hi"}]}`))
	rec = httptest.NewRecorder()
	d2.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("grouped steer with failing agent: status %d, want 502", rec.Code)
	}
	mu.Lock()
	chats = llamaChats
	mu.Unlock()
	if chats != 0 {
		t.Fatalf("failing swap still served %d chats, want 0 (no fallback)", chats)
	}
	found := false
	for _, e := range d2.activity.recent(50) {
		if e.Kind == "route" && e.Detail == "engine swap failed" {
			found = true
		}
	}
	if !found {
		t.Error("no activity entry records the engine swap failure")
	}
}

// TestNonAutoModesUnchangedWithAutoPolicy is the regression matrix
// for 26.10: in a NON-auto mode, defining an auto policy (shadow)
// must not change any routing outcome. It mirrors the v0.11.0
// shadow matrix but runs in away mode (default Jarvis).
func TestNonAutoModesUnchangedWithAutoPolicy(t *testing.T) {
	rec := &servedRecorder{served: map[string][]string{}}
	anton := autoBackend(rec, "Anton", map[string]int64{"qwen3:8b": 6 << 30})
	defer anton.Close()
	jarvis := autoBackend(rec, "Jarvis", map[string]int64{"qwen3:14b": 9 << 30})
	defer jarvis.Close()

	build := func(withAuto bool) *Dispatcher {
		autoMode := ""
		if withAuto {
			autoMode = `
  auto:
    default: Anton
    wake: true
    policy: auto
    auto: {wake_for_roles: [coder, heavy]}`
		}
		cfgText := `
backends:
  Anton: {url: "` + anton.URL + `", default_model: "qwen3:8b", vram_gb: 8, tier: light}
  Jarvis: {url: "` + jarvis.URL + `", default_model: "qwen3:14b", vram_gb: 12, tier: heavy, mac: "AA:BB:CC:DD:EE:FF"}
roles:
  brain: {default: "qwen3:8b", overrides: {Jarvis: "qwen3:14b"}}
  coder: "qwen3-coder:30b"
  heavy: "qwen3-coder:30b"
default_mode: away
modes:
  home: {default: Anton}
  away: {default: Jarvis, wake: true}` + autoMode + `
server:
  state_file: "` + filepath.Join(t.TempDir(), "mode.json") + `"
`
		cfg, err := parseConfig([]byte(cfgText))
		if err != nil {
			t.Fatal(err)
		}
		return NewDispatcher(cfg)
	}

	cases := []struct{ name, body, header string }{
		{"role", `{"model":"brain","prompt":"hi"}`, ""},
		{"explicit", `{"model":"qwen3:8b","prompt":"hi"}`, ""},
		{"explicit unknown", `{"model":"vendor/unknown:7b","prompt":"hi"}`, ""},
		{"header pin", `{"model":"brain","prompt":"hi"}`, "Anton"},
		{"model-less", `{"prompt":"hi"}`, ""},
	}
	outcomes := map[string]string{}
	for _, withAuto := range []bool{false, true} {
		d := build(withAuto)
		for _, tc := range cases {
			rec.mu.Lock()
			rec.served = map[string][]string{}
			rec.mu.Unlock()
			r := postGenerate(t, d, tc.body, tc.header)
			if r.Code != http.StatusOK {
				t.Fatalf("withAuto=%v case %s: status %d body %s", withAuto, tc.name, r.Code, r.Body.String())
			}
			key := "plain|"
			if withAuto {
				key = "shadow|"
			}
			outcomes[key+tc.name] = snapshotServed(rec.served)
		}
	}
	for _, tc := range cases {
		if outcomes["plain|"+tc.name] != outcomes["shadow|"+tc.name] {
			t.Errorf("case %s: away-mode routing differs with an auto policy defined:\n plain:  %s\n shadow: %s",
				tc.name, outcomes["plain|"+tc.name], outcomes["shadow|"+tc.name])
		}
	}
}
