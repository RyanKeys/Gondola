package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Section 26 tests: the shadow scorer's decision table, the config
// validation for the new fields, and the guarantee that shadow
// evaluation never changes a routed decision.

func autoTestConfig(t *testing.T) *Config {
	t.Helper()
	c := &Config{
		Backends: map[string]BackendCfg{
			"Anton": {
				URL: "http://127.0.0.1:1", DefaultModel: "qwen3:8b",
				VRAMGB: 8, Tier: "light",
			},
			"Jarvis": {
				URL: "http://127.0.0.1:2", DefaultModel: "qwen3:14b",
				MAC: "AA:BB:CC:DD:EE:FF", VRAMGB: 12, Tier: "heavy",
			},
		},
		Roles: map[string]RoleTarget{
			"brain":   {Default: "qwen3:8b", Overrides: map[string]string{"Jarvis": "qwen3:14b"}},
			"coder":   {Default: "qwen3-coder:30b"},
			"heavy":   {Default: "qwen3-coder:30b"},
			"utility": {Default: "qwen3:4b-instruct"},
		},
		DefaultMode: "home",
		Modes: map[string]ModeCfg{
			"home": {Default: "Anton"},
			"away": {Default: "Jarvis", Wake: true},
			"auto": {Default: "Anton", Wake: true, Policy: "auto", Auto: &AutoCfg{}},
		},
	}
	if err := c.validate(); err != nil {
		t.Fatalf("auto test config invalid: %v", err)
	}
	return c
}

func autoPolicy(t *testing.T, c *Config) AutoCfg {
	t.Helper()
	p, ok := c.AutoPolicy()
	if !ok {
		t.Fatal("test config should yield an auto policy")
	}
	return p
}

func sigUp(resident map[string]int64) backendSignals {
	if resident == nil {
		resident = map[string]int64{}
	}
	return backendSignals{Up: true, Resident: resident, TPS: map[string]float64{}}
}

func TestAutoLightRoleNeverWakesSleepingBackend(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	req := autoRequest{Requested: "brain", Role: "brain", ActualBackend: "Anton", ActualServed: "qwen3:8b", EstOutputTokens: 512}
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3:8b": 6 << 30}),
		"Jarvis": {Up: false, Resident: map[string]int64{}, TPS: map[string]float64{}},
	}
	dec := c.evaluateAuto(p, req, sig)
	if dec.Backend != "Anton" {
		t.Fatalf("light role with Jarvis asleep: would = %s, want Anton", dec.Backend)
	}
	for _, cand := range dec.Candidates {
		if cand.Backend == "Jarvis" && cand.Excluded == "" {
			t.Errorf("Jarvis should be excluded for a light role while down, got %+v", cand)
		}
	}
}

func TestAutoHeavyRoleWakesWhenActualBusy(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	req := autoRequest{Requested: "heavy", Role: "heavy", ActualBackend: "Anton", ActualServed: "qwen3-coder:30b", EstOutputTokens: 1000}
	anton := sigUp(map[string]int64{"qwen3-coder:30b": 7 << 30})
	anton.InFlight = 2
	anton.TPS["qwen3-coder:30b"] = 20 // queue = 2 x 50s, gen = 50s -> 150s
	sig := map[string]backendSignals{
		"Anton":  anton,
		"Jarvis": {Up: false, Resident: map[string]int64{}, TPS: map[string]float64{}}, // wake 20 + cold 30 + gen 20 = 70s
	}
	dec := c.evaluateAuto(p, req, sig)
	if dec.Backend != "Jarvis" {
		t.Fatalf("heavy role with Anton busy: would = %s, want Jarvis; candidates %+v", dec.Backend, dec.Candidates)
	}
	if dec.AntiFlap {
		t.Errorf("a 150s -> 70s saving must clear the anti-flap margin")
	}
}

func TestAutoResidentBeatsColdForShortRequest(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	req := autoRequest{Requested: "brain", Role: "brain", ActualBackend: "Anton", ActualServed: "qwen3:8b", EstOutputTokens: 100}
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3:8b": 6 << 30}), // gen 100/25 = 4s, resident
		"Jarvis": sigUp(nil),                                   // gen 100/50 = 2s but cold +30s
	}
	dec := c.evaluateAuto(p, req, sig)
	if dec.Backend != "Anton" {
		t.Fatalf("short request: would = %s, want Anton (resident beats cold)", dec.Backend)
	}
	if !strings.Contains(dec.TopFactor, "resident") {
		t.Errorf("top factor should name residency, got %q", dec.TopFactor)
	}
}

func TestAutoNoCandidateFailsLoudlyInShadow(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	req := autoRequest{Requested: "brain", Role: "brain", ActualBackend: "Anton", ActualServed: "qwen3:8b", EstOutputTokens: 512}
	down := backendSignals{Up: false, Resident: map[string]int64{}, TPS: map[string]float64{}}
	// Anton has no MAC in this config and brain may not wake Jarvis.
	sig := map[string]backendSignals{"Anton": down, "Jarvis": down}
	dec := c.evaluateAuto(p, req, sig)
	if !dec.NoCandidate || dec.Backend != "" {
		t.Fatalf("all candidates down: got %+v, want NoCandidate with no winner", dec)
	}
}

func TestAutoFitCeilingExcludesTooSmallBackend(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	req := autoRequest{Requested: "coder", Role: "coder", ActualBackend: "Jarvis", ActualServed: "qwen3-coder:30b", EstOutputTokens: 200}
	sig := map[string]backendSignals{
		"Anton":  sigUp(nil),
		"Jarvis": sigUp(map[string]int64{"qwen3-coder:30b": 10 << 30}), // observed 10 GiB: fits Jarvis (12), not Anton (8)
	}
	dec := c.evaluateAuto(p, req, sig)
	if dec.Backend != "Jarvis" {
		t.Fatalf("fit ceiling: would = %s, want Jarvis", dec.Backend)
	}
	for _, cand := range dec.Candidates {
		if cand.Backend == "Anton" && !strings.Contains(cand.Excluded, "fit ceiling") {
			t.Errorf("Anton should be excluded by the fit ceiling, got %+v", cand)
		}
	}
	// allow_spill lifts the ceiling.
	p.AllowSpill = true
	dec = c.evaluateAuto(p, req, sig)
	for _, cand := range dec.Candidates {
		if cand.Backend == "Anton" && cand.Excluded != "" {
			t.Errorf("allow_spill should admit Anton, got exclusion %q", cand.Excluded)
		}
	}
}

func TestAutoAntiFlapKeepsIncumbentOnNearTie(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	// Anton resident at a measured 48 tok/s vs Jarvis cold at the
	// heavy-tier prior 50: Jarvis's raw score is a hair better once
	// output is huge, but nowhere near 20% better.
	req := autoRequest{Requested: "brain", Role: "brain", ActualBackend: "Jarvis", ActualServed: "qwen3:14b", EstOutputTokens: 512}
	anton := sigUp(map[string]int64{"qwen3:8b": 6 << 30})
	anton.TPS["qwen3:8b"] = 500 // Anton gen ~1s, resident
	jarvis := sigUp(nil)
	jarvis.TPS["qwen3:14b"] = 500 // Jarvis gen ~1s, but cold +30s: clearly worse, sanity baseline
	sig := map[string]backendSignals{"Anton": anton, "Jarvis": jarvis}
	dec := c.evaluateAuto(p, req, sig)
	if dec.Backend != "Anton" {
		t.Fatalf("baseline: would = %s, want Anton", dec.Backend)
	}
	// Now make Jarvis resident too and marginally faster: raw winner
	// Jarvis by ~2%, inside the 20% margin -> anti-flap keeps Anton.
	req.ActualBackend, req.ActualServed = "Anton", "qwen3:8b"
	jarvis.Resident = map[string]int64{"qwen3:14b": 9 << 30}
	jarvis.TPS["qwen3:14b"] = 510
	anton.TPS["qwen3:8b"] = 500
	sig["Jarvis"] = jarvis
	dec = c.evaluateAuto(p, req, sig)
	if !dec.AntiFlap || dec.Backend != "Anton" {
		t.Fatalf("near tie: got antiFlap=%v would=%s, want anti-flap keeping Anton", dec.AntiFlap, dec.Backend)
	}
}

func TestAutoExplicitModelPassThrough(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	// The explicit model is Anton's default and resident there; the
	// shadow winner must name that exact model, never a substitute.
	req := autoRequest{Requested: "qwen3:8b", ActualBackend: "Anton", ActualServed: "qwen3:8b", EstOutputTokens: 200}
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3:8b": 6 << 30}),
		"Jarvis": sigUp(nil),
	}
	dec := c.evaluateAuto(p, req, sig)
	if dec.Model != "qwen3:8b" {
		t.Fatalf("explicit model: would serve %q, want the exact requested model", dec.Model)
	}
	// A model no backend has evidence for: shadow keeps the actual
	// route and says why, instead of inventing an inventory.
	req = autoRequest{Requested: "vendor/unknown:7b", ActualBackend: "Jarvis", ActualServed: "vendor/unknown:7b", EstOutputTokens: 200}
	dec = c.evaluateAuto(p, req, sig)
	if dec.Backend != "Jarvis" || dec.Model != "vendor/unknown:7b" {
		t.Fatalf("unknown explicit model: got %s/%s, want the actual route kept", dec.Backend, dec.Model)
	}
	// A header pin is an order.
	req = autoRequest{Requested: "brain", Role: "brain", ActualBackend: "Anton", ActualServed: "qwen3:8b", HeaderPin: true}
	dec = c.evaluateAuto(p, req, sig)
	if dec.Backend != "Anton" || !strings.Contains(dec.TopFactor, "pin") {
		t.Fatalf("header pin: got %+v, want the pinned backend with the pin named", dec)
	}
}

func TestAutoGroupedBackendPaysSwapAndPeerQueue(t *testing.T) {
	c := autoTestConfig(t)
	// Put Anton and a second Anton engine in one group.
	anton := c.Backends["Anton"]
	anton.Group = "anton-gpu"
	c.Backends["Anton"] = anton
	c.Backends["AntonLlama"] = BackendCfg{
		URL: "http://127.0.0.1:3", DefaultModel: "qwen3-coder:30b", Dialect: "openai",
		Group: "anton-gpu", Tier: "light",
	}
	c.Roles["coder"] = RoleTarget{Default: "qwen3-coder:30b", Overrides: map[string]string{"AntonLlama": "qwen3-coder:30b"}}
	if err := c.validate(); err != nil {
		// Grouped backends require agent fields (section 25.7); add them.
		a := c.Backends["Anton"]
		a.AgentURL, a.AgentName = "http://127.0.0.1:9", "ollama"
		c.Backends["Anton"] = a
		l := c.Backends["AntonLlama"]
		l.AgentURL, l.AgentName = "http://127.0.0.1:9", "llama"
		c.Backends["AntonLlama"] = l
		if err := c.validate(); err != nil {
			t.Fatalf("grouped config invalid: %v", err)
		}
	}
	p := autoPolicy(t, c)
	req := autoRequest{Requested: "coder", Role: "coder", ActualBackend: "Anton", ActualServed: "qwen3-coder:30b", EstOutputTokens: 300}
	antonSig := sigUp(nil)
	antonSig.GroupResident = "Anton"
	antonSig.InFlight = 1
	llamaSig := backendSignals{Up: false, Resident: map[string]int64{}, TPS: map[string]float64{}, GroupResident: "Anton"}
	sig := map[string]backendSignals{
		"Anton":      antonSig,
		"AntonLlama": llamaSig,
		"Jarvis":     sigUp(nil),
	}
	dec := c.evaluateAuto(p, req, sig)
	var llama *autoCandidate
	for i := range dec.Candidates {
		if dec.Candidates[i].Backend == "AntonLlama" {
			llama = &dec.Candidates[i]
		}
	}
	if llama == nil {
		t.Fatal("AntonLlama missing from candidates")
	}
	if llama.Excluded != "" {
		t.Fatalf("grouped non-resident backend should be scored (swap), not excluded: %q", llama.Excluded)
	}
	if llama.ColdSec != p.SwapPenaltySec {
		t.Errorf("grouped candidate cold term = %.1f, want the swap penalty %.1f", llama.ColdSec, p.SwapPenaltySec)
	}
	if llama.QueueSec <= 0 {
		t.Errorf("grouped candidate queue should include its group peer's in-flight request, got %.1f", llama.QueueSec)
	}
}

func TestFormatShadowLine(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	req := autoRequest{Requested: "brain", Role: "brain", ActualBackend: "Anton", ActualServed: "qwen3:8b", EstOutputTokens: 100}
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3:8b": 6 << 30}),
		"Jarvis": sigUp(nil),
	}
	dec := c.evaluateAuto(p, req, sig)
	line, activity := formatShadow("home", req, dec)
	for _, want := range []string{"SHADOW mode=home", "model=brain", "would=Anton/qwen3:8b", "actual=Anton/qwen3:8b", "change=false", "factor=", "candidates=["} {
		if !strings.Contains(line, want) {
			t.Errorf("shadow line missing %q:\n%s", want, line)
		}
	}
	if !strings.Contains(activity, "shadow: would Anton/qwen3:8b") {
		t.Errorf("activity shadow text unexpected: %q", activity)
	}
}

func TestAutoConfigValidation(t *testing.T) {
	base := `
backends:
  primary: {url: "http://127.0.0.1:11434", default_model: "m1", vram_gb: 8, tier: light}
roles:
  brain: m1
  coder: m2
default_mode: home
modes:
  home: {default: primary}
  auto:
    default: primary
    policy: auto
    auto: {wake_for_roles: [coder], min_saving_pct: 25}
`
	if _, err := parseConfig([]byte(base)); err != nil {
		t.Fatalf("valid auto config rejected: %v", err)
	}
	bad := []string{
		// unknown tier
		strings.Replace(base, "tier: light", "tier: huge", 1),
		// negative vram
		strings.Replace(base, "vram_gb: 8", "vram_gb: -1", 1),
		// unknown policy
		strings.Replace(base, "policy: auto", "policy: magic", 1),
		// wake_for_roles naming an undefined role
		strings.Replace(base, "[coder]", "[ghost]", 1),
		// min_saving_pct out of range
		strings.Replace(base, "min_saving_pct: 25", "min_saving_pct: 250", 1),
		// negative penalty
		strings.Replace(base, "min_saving_pct: 25", "min_saving_pct: 25, wake_penalty_sec: -5", 1),
		// negative output prior sample count
		strings.Replace(base, "min_saving_pct: 25", "min_saving_pct: 25, output_prior_samples: -1", 1),
		// trust threshold above the window size
		strings.Replace(base, "min_saving_pct: 25", "min_saving_pct: 25, output_prior_samples: 10, output_prior_min_samples: 20", 1),
	}
	for i, content := range bad {
		if _, err := parseConfig([]byte(content)); err == nil {
			t.Errorf("bad auto config %d loaded without error", i)
		}
	}
	// A config with no auto anything still loads (old configs are
	// unchanged) and yields no policy.
	old := `
backends:
  primary: {url: "http://127.0.0.1:11434", default_model: "m1"}
default_mode: home
modes:
  home: {default: primary}
`
	c, err := parseConfig([]byte(old))
	if err != nil {
		t.Fatalf("old config rejected: %v", err)
	}
	if _, ok := c.AutoPolicy(); ok {
		t.Error("old config should yield no auto policy (shadow off)")
	}
}

// TestShadowDoesNotChangeRouting runs the same request matrix
// through two dispatchers — one with an auto policy defined, one
// without — against live test backends, and requires byte-identical
// routing outcomes (backend reached + model served). It also checks
// the shadow verdict lands on the activity entry of the
// policy-carrying dispatcher.
func TestShadowDoesNotChangeRouting(t *testing.T) {
	served := map[string][]string{} // backend name -> models it was asked to serve
	mkBackend := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/version" || r.URL.Path == "/api/ps" {
				if r.URL.Path == "/api/ps" {
					_, _ = w.Write([]byte(`{"models":[{"name":"qwen3:8b","size_vram":6000000000}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"version":"0"}`))
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &body)
			served[name] = append(served[name], body.Model)
			_, _ = w.Write([]byte(`{"model":"` + body.Model + `","response":"ok","eval_count":10,"eval_duration":1000000000}`))
		}))
	}
	anton := mkBackend("Anton")
	defer anton.Close()
	jarvis := mkBackend("Jarvis")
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
default_mode: home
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

	routingOutcomes := map[string]string{}
	cases := []struct{ name, body, header string }{
		{"role", `{"model":"brain","prompt":"hi"}`, ""},
		{"explicit", `{"model":"qwen3:8b","prompt":"hi"}`, ""},
		{"explicit unknown", `{"model":"vendor/unknown:7b","prompt":"hi"}`, ""},
		{"header pin", `{"model":"brain","prompt":"hi"}`, "Jarvis"},
		{"model-less", `{"prompt":"hi"}`, ""},
	}
	for _, withAuto := range []bool{false, true} {
		d := build(withAuto)
		for _, tc := range cases {
			served = map[string][]string{}
			req := httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(tc.body))
			if tc.header != "" {
				req.Header.Set("X-Backend", tc.header)
			}
			rec := httptest.NewRecorder()
			d.Routes().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("withAuto=%v case %s: status %d body %s", withAuto, tc.name, rec.Code, rec.Body.String())
			}
			key := "plain"
			if withAuto {
				key = "shadow"
			}
			routingOutcomes[key+"|"+tc.name] = snapshotServed(served)
		}
		if withAuto {
			// Shadow verdicts are async; wait for one to land.
			deadline := time.Now().Add(3 * time.Second)
			found := false
			for time.Now().Before(deadline) && !found {
				for _, e := range d.activity.recent(50) {
					if e.Kind == "route" && e.Shadow != "" {
						found = true
					}
				}
				if !found {
					time.Sleep(20 * time.Millisecond)
				}
			}
			if !found {
				t.Error("no shadow verdict landed on any activity entry")
			}
		}
	}
	for _, tc := range cases {
		plain, shadow := routingOutcomes["plain|"+tc.name], routingOutcomes["shadow|"+tc.name]
		if plain != shadow {
			t.Errorf("case %s: routing differs with shadow on:\n plain:  %s\n shadow: %s", tc.name, plain, shadow)
		}
	}
}

func snapshotServed(served map[string][]string) string {
	names := []string{"Anton", "Jarvis"}
	var parts []string
	for _, n := range names {
		parts = append(parts, n+"="+strings.Join(served[n], ","))
	}
	return strings.Join(parts, " ")
}

// Section 26.11a tests: the measured output prior. A request's
// output cap (num_predict / max_tokens) is a ceiling, not the
// estimate: the expected output comes from the serving
// backend+model's recent eval_count history (p90), with the cap
// and the 512-token default as fallbacks when there is no trusted
// history.

func TestAutoOutputPriorCapIsCeiling(t *testing.T) {
	if got := estOutputTokens(34000, 100); got != 100 {
		t.Errorf("cap 34000 with prior 100: got %d, want 100 (the prior is the estimate, the cap the ceiling)", got)
	}
	if got := estOutputTokens(50, 100); got != 50 {
		t.Errorf("cap 50 with prior 100: got %d, want 50 (a smaller cap still wins)", got)
	}
	if got := estOutputTokens(0, 100); got != 100 {
		t.Errorf("no cap with prior 100: got %d, want 100", got)
	}
}

func TestAutoOutputPriorScoresHugeCapAsPrior(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	req := autoRequest{
		Requested: "heavy", Role: "heavy", ActualBackend: "Anton", ActualServed: "qwen3-coder:30b",
		EstOutputTokens: 34000,
		OutputPrior:     map[string]int{priorKey("Anton", "qwen3-coder:30b"): 100},
	}
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3-coder:30b": 7 << 30}), // resident, gen 100/25 = 4s
		"Jarvis": sigUp(nil),                                          // cold +30s, gen 100/50 = 2s
	}
	dec := c.evaluateAuto(p, req, sig)
	for _, cand := range dec.Candidates {
		if cand.Backend == "Anton" && cand.GenSec > 10 {
			t.Errorf("Anton should score off the 100-token prior (4s), not the 34000 cap: %+v", cand)
		}
	}
	if dec.Backend != "Anton" {
		t.Errorf("with the prior, resident Anton should win: would = %s, candidates %+v", dec.Backend, dec.Candidates)
	}
}

func TestAutoOutputPriorNoHistoryFallsBack(t *testing.T) {
	if got := estOutputTokens(34000, 0); got != 34000 {
		t.Errorf("cap with no history: got %d, want 34000 (existing behaviour)", got)
	}
	if got := estOutputTokens(0, 0); got != defaultEstOutputTokens {
		t.Errorf("no cap, no history: got %d, want %d", got, defaultEstOutputTokens)
	}
	// And a scored request with no prior entry keeps the cap-based
	// verdict it had before section 26.11a.
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	req := autoRequest{Requested: "heavy", Role: "heavy", ActualBackend: "Anton", ActualServed: "qwen3-coder:30b", EstOutputTokens: 1000}
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3-coder:30b": 7 << 30}),
		"Jarvis": {Up: false, Resident: map[string]int64{}, TPS: map[string]float64{}},
	}
	dec := c.evaluateAuto(p, req, sig)
	if dec.Backend != "Anton" {
		t.Errorf("no-history request should keep the cap-based verdict: would = %s", dec.Backend)
	}
}

func TestOutputPriorsFromActivityRing(t *testing.T) {
	resp := func(backend, model string, evalCount int) activityEntry {
		return activityEntry{Kind: "response", Backend: backend, Served: model, EvalCount: evalCount}
	}
	// p90 of a trusted window: 10 samples, counts 10..100 (newest
	// first); the nearest-rank p90 is the 9th smallest = 90.
	var entries []activityEntry
	for i := 100; i >= 10; i -= 10 {
		entries = append(entries, resp("Anton", "qwen3:8b", i))
	}
	priors := outputPriors(entries, 50, 5)
	if got := priors[priorKey("Anton", "qwen3:8b")]; got != 90 {
		t.Errorf("p90 of 10..100: got %d, want 90", got)
	}
	// Non-response entries and eval_count <= 0 never enter the prior:
	// only the 5 eval'd responses count, p90 = 5.
	mixed := []activityEntry{
		resp("Anton", "qwen3:8b", 0), // errored or cancelled: no counter
		{Kind: "route", Backend: "Anton", Served: "qwen3:8b", EvalCount: 777},
		resp("Anton", "qwen3:8b", 1), resp("Anton", "qwen3:8b", 2),
		resp("Anton", "qwen3:8b", 3), resp("Anton", "qwen3:8b", 4),
		resp("Anton", "qwen3:8b", 5),
	}
	priors = outputPriors(mixed, 50, 5)
	if got := priors[priorKey("Anton", "qwen3:8b")]; got != 5 {
		t.Errorf("filtered window p90: got %d, want 5 (only the eval'd responses count)", got)
	}
	// Below the trust threshold: absent.
	if _, ok := outputPriors(mixed[:4], 50, 5)[priorKey("Anton", "qwen3:8b")]; ok {
		t.Error("4 samples with a trust threshold of 5 must yield no prior")
	}
	// The window keeps the NEWEST `samples` responses, and pairs
	// stay separate: Anton's newest 3 of 50..10 give p90 50, not
	// the oldest entries' 30.
	window := []activityEntry{
		resp("Anton", "m1", 50), resp("Anton", "m1", 40), resp("Anton", "m1", 30),
		resp("Anton", "m1", 20), resp("Anton", "m1", 10),
		resp("Jarvis", "m1", 80), resp("Jarvis", "m1", 70), resp("Jarvis", "m1", 60),
		resp("Jarvis", "m1", 55), resp("Jarvis", "m1", 50),
	}
	priors = outputPriors(window, 3, 1)
	if got := priors[priorKey("Anton", "m1")]; got != 50 {
		t.Errorf("window of 3: got %d, want 50 (newest, not oldest)", got)
	}
	if got := priors[priorKey("Jarvis", "m1")]; got != 80 {
		t.Errorf("Jarvis window p90: got %d, want 80", got)
	}
}

func TestAutoOutputPriorDefaults(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	if p.OutputPriorSamples != defaultOutputPriorSamples {
		t.Errorf("default output_prior_samples: got %d, want %d", p.OutputPriorSamples, defaultOutputPriorSamples)
	}
	if p.OutputPriorMinSamples != defaultOutputPriorMinSamples {
		t.Errorf("default output_prior_min_samples: got %d, want %d", p.OutputPriorMinSamples, defaultOutputPriorMinSamples)
	}
}

// Section 26.11b tests: the residency credit for openai-dialect
// backends. A llama.cpp router has no /api/ps to probe, so the
// activity ring is the evidence source: a backend whose most recent
// completed response served its configured default model within the
// window is credited resident, and its cold-load penalty drops to
// zero. Older than the window, no entry, or a newer response for a
// different model: behaviour unchanged.

func TestResidencyCreditFromActivityRing(t *testing.T) {
	c := &Config{Backends: map[string]BackendCfg{
		"Llama": {URL: "http://127.0.0.1:3", Dialect: "openai", DefaultModel: "qwen3:30b"},
		"Anton": {URL: "http://127.0.0.1:1", DefaultModel: "qwen3:8b"},
	}}
	bound := time.Duration(defaultResidencyCreditMinutes) * time.Minute
	// Inside the bound: the most recent completed response served
	// the default model.
	entries := []activityEntry{
		{Kind: "response", Backend: "Llama", Served: "qwen3:30b", Time: time.Now().Add(-5 * time.Minute)},
	}
	if !residencyCredit(entries, c, bound)["Llama"] {
		t.Error("a default-model response 5 minutes ago must earn the credit")
	}
	// Outside the bound: behaviour unchanged.
	entries[0].Time = time.Now().Add(-61 * time.Minute)
	if residencyCredit(entries, c, bound)["Llama"] {
		t.Error("a response older than the bound must not earn the credit")
	}
	// No entry: behaviour unchanged.
	if len(residencyCredit(nil, c, bound)) != 0 {
		t.Error("no response entry must yield no credit")
	}
	// The most recent completed response served a different model:
	// the default model's residency is not evidenced.
	newer := []activityEntry{
		{Kind: "response", Backend: "Llama", Served: "other:7b", Time: time.Now()},
		{Kind: "response", Backend: "Llama", Served: "qwen3:30b", Time: time.Now().Add(-time.Minute)},
	}
	if residencyCredit(newer, c, bound)["Llama"] {
		t.Error("a newer response for a different model must not earn the credit")
	}
	// A non-openai backend is never credited from the ring: /api/ps
	// is its evidence source.
	native := []activityEntry{
		{Kind: "response", Backend: "Anton", Served: "qwen3:8b", Time: time.Now()},
	}
	if residencyCredit(native, c, bound)["Anton"] {
		t.Error("a non-openai backend must not earn the ring credit")
	}
}

func TestAutoResidencyCreditZeroesColdLoadPenalty(t *testing.T) {
	c := &Config{Backends: map[string]BackendCfg{
		"Llama": {URL: "http://127.0.0.1:3", Dialect: "openai", DefaultModel: "qwen3:8b", Tier: "light"},
	}}
	d := NewDispatcher(c)
	p := AutoCfg{}.withDefaults()
	sig := map[string]backendSignals{"Llama": sigUp(nil)}

	// No ring evidence: the full cold-load penalty stands.
	dec := c.evaluateAuto(p, autoRequest{}, sig)
	if len(dec.Candidates) != 1 {
		t.Fatalf("expected one candidate, got %+v", dec.Candidates)
	}
	if dec.Candidates[0].Resident || dec.Candidates[0].ColdSec != p.ColdLoadPenaltySec {
		t.Errorf("without credit the openai backend pays the cold-load penalty: %+v", dec.Candidates[0])
	}

	// A default-model response inside the bound credits residency:
	// ColdSec drops to zero, and the snapshot is not mutated.
	d.activity.add(activityEntry{Kind: "response", Backend: "Llama", Served: "qwen3:8b"})
	credited := d.withResidencyCredit(sig, p)
	dec = c.evaluateAuto(p, autoRequest{}, credited)
	if !dec.Candidates[0].Resident || dec.Candidates[0].ColdSec != 0 {
		t.Errorf("credited backend must score as resident with no cold load: %+v", dec.Candidates[0])
	}
	if _, ok := sig["Llama"].Resident["qwen3:8b"]; ok {
		t.Error("withResidencyCredit must not mutate the original snapshot")
	}

	// The credit applies only while the backend is up.
	down := map[string]backendSignals{"Llama": {Up: false, Resident: map[string]int64{}, TPS: map[string]float64{}}}
	if got := d.withResidencyCredit(down, p)["Llama"]; got.Resident["qwen3:8b"] != 0 || len(got.Resident) != 0 {
		t.Errorf("a down backend must not earn the credit: %+v", got)
	}
}

func TestAutoResidencyCreditDefaults(t *testing.T) {
	p := AutoCfg{}.withDefaults()
	if p.ResidencyCreditMinutes != defaultResidencyCreditMinutes {
		t.Errorf("default residency_credit_minutes: got %d, want %d", p.ResidencyCreditMinutes, defaultResidencyCreditMinutes)
	}
	c := autoTestConfig(t)
	if got := autoPolicy(t, c); got.ResidencyCreditMinutes != defaultResidencyCreditMinutes {
		t.Errorf("auto policy default residency_credit_minutes: got %d, want %d", got.ResidencyCreditMinutes, defaultResidencyCreditMinutes)
	}
	autoMode := c.Modes["auto"]
	autoMode.Auto = &AutoCfg{ResidencyCreditMinutes: -1}
	c.Modes["auto"] = autoMode
	if err := c.validate(); err == nil {
		t.Error("negative residency_credit_minutes must fail validation")
	}
}

func TestAutoFailurePenaltySteersAroundUnhealthyBackend(t *testing.T) {
	c := autoTestConfig(t)
	p := autoPolicy(t, c)
	p.FailureWindowSec = 90
	p.FailurePenaltySec = 120
	req := autoRequest{Requested: "coder", Role: "coder", ActualBackend: "Anton", ActualServed: "qwen3-coder:30b", EstOutputTokens: 100}
	// Model fits both backends (observed size 7GiB). Jarvis is faster (heavy tier).
	sig := map[string]backendSignals{
		"Anton":  sigUp(map[string]int64{"qwen3-coder:30b": 7 << 30}), // healthy, 25 tok/s
		"Jarvis": sigUp(map[string]int64{"qwen3-coder:30b": 7 << 30}), // healthy, 50 tok/s
	}
	dec := c.evaluateAuto(p, req, sig)
	if dec.Backend != "Jarvis" {
		t.Fatalf("baseline: want Jarvis, got %s (%+v)", dec.Backend, dec.Candidates)
	}
	// Apply recent failure penalty to Jarvis (as scorer would see from tracker).
	sig["Jarvis"] = backendSignals{Up: true, Resident: map[string]int64{"qwen3-coder:30b": 7 << 30}, TPS: map[string]float64{}, FailurePenaltySec: 120, RecentFailures: 1}
	dec = c.evaluateAuto(p, req, sig)
	if dec.Backend != "Anton" {
		t.Fatalf("penalized Jarvis should be steered around, got %s (%+v)", dec.Backend, dec.Candidates)
	}
	for _, cand := range dec.Candidates {
		if cand.Backend == "Jarvis" {
			if cand.FailureSec != 120 || cand.Failures != 1 {
				t.Fatalf("jarvis failure terms not propagated: %+v", cand)
			}
			if cand.Expected <= 120 {
				t.Fatalf("expected should include failure penalty: %+v", cand)
			}
		}
	}
}

func TestAutoFailurePenaltyDecaysAndReadmits(t *testing.T) {
	ft := newFailureTracker()
	now := time.Now()
	ft.record("Jarvis", now.Add(-100*time.Second)) // outside 90s window
	p, n := ft.penalty("Jarvis", now, 90, 120)
	if p != 0 || n != 0 {
		t.Fatalf("old failure should decay away: p=%v n=%d", p, n)
	}

	ft = newFailureTracker()
	ft.record("Jarvis", now.Add(-45*time.Second)) // half-life in linear decay
	p, n = ft.penalty("Jarvis", now, 90, 120)
	if n != 1 {
		t.Fatalf("recent failure should count: n=%d", n)
	}
	if p < 55 || p > 65 {
		t.Fatalf("expected ~60s linear decay penalty, got %v", p)
	}
	// After window passes, no penalty (readmission).
	p, n = ft.penalty("Jarvis", now.Add(46*time.Second), 90, 120)
	if p != 0 || n != 0 {
		t.Fatalf("failure should age out: p=%v n=%d", p, n)
	}
}

func TestAutoFailoverPicksHealthyBackendOnConnectFailure(t *testing.T) {
	// unhealthy backend returns connection error; healthy serves.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, _, _ := hj.Hijack()
		conn.Close()
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"qwen3-coder:30b","message":{"role":"assistant","content":"ok"},"done":true,"eval_count":1,"eval_duration":1000000}`))
	}))
	defer good.Close()

	c := &Config{
		Backends: map[string]BackendCfg{
			"Anton":  {URL: good.URL, DefaultModel: "qwen3-coder:30b", VRAMGB: 8, Tier: "light"},
			"Jarvis": {URL: bad.URL, DefaultModel: "qwen3-coder:30b", VRAMGB: 12, Tier: "heavy", MAC: "AA:BB:CC:DD:EE:FF"},
		},
		Roles:       map[string]RoleTarget{"coder": {Default: "qwen3-coder:30b"}},
		DefaultMode: "auto",
		Modes: map[string]ModeCfg{
			"auto": {Default: "Jarvis", Wake: false, Policy: "auto", Auto: &AutoCfg{FailurePenaltySec: 120, FailureWindowSec: 90}},
		},
	}
	if err := c.validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	d := NewDispatcher(c)
	// Seed signal cache so scorer sees Jarvis as "up" with model resident and
	// faster tier, making it the preferred candidate before the connect failure.
	d.sigCache.mu.Lock()
	d.sigCache.at = time.Now()
	d.sigCache.sig = map[string]backendSignals{
		"Anton":  {Up: true, Resident: map[string]int64{"qwen3-coder:30b": 1}, TPS: map[string]float64{}},
		"Jarvis": {Up: true, Resident: map[string]int64{"qwen3-coder:30b": 1}, TPS: map[string]float64{}},
	}
	d.sigCache.mu.Unlock()

	body := `{"model":"coder","messages":[{"role":"user","content":"hi"}],"stream":false}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	d.proxy(rec, req, "/v1/chat/completions")
	res := rec.Result()
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("expected failover to healthy backend, got status=%d body=%s", res.StatusCode, string(b))
	}
	// Failure should be recorded for Jarvis.
	p, n := d.failures.penalty("Jarvis", time.Now(), 90, 120)
	if n == 0 || p <= 0 {
		t.Fatalf("expected recorded failure penalty for Jarvis, got p=%v n=%d", p, n)
	}
}

func TestAutoFailurePenaltyConfigValidationAndDefaults(t *testing.T) {
	c := autoTestConfig(t)
	// defaults applied
	p := autoPolicy(t, c)
	if p.FailureWindowSec != defaultFailureWindowSec || p.FailurePenaltySec != defaultFailurePenaltySec {
		t.Fatalf("defaults not applied: window=%v penalty=%v", p.FailureWindowSec, p.FailurePenaltySec)
	}
	// negative rejected
	bad := *c
	bad.Modes = map[string]ModeCfg{"auto": {Default: "Anton", Policy: "auto", Auto: &AutoCfg{FailureWindowSec: -1}}}
	if err := bad.validate(); err == nil {
		t.Fatal("negative failure_window_sec should be rejected")
	}
	bad2 := *c
	bad2.Modes = map[string]ModeCfg{"auto": {Default: "Anton", Policy: "auto", Auto: &AutoCfg{FailurePenaltySec: -1}}}
	if err := bad2.validate(); err == nil {
		t.Fatal("negative failure_penalty_sec should be rejected")
	}
}
