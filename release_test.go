package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Section 29 tests. The fake backend is warm_test.go's llama.cpp
// router, which also records /models/unload calls, so "untouched"
// and "exactly these models" are assertions, not hopes. The
// immediate-attempt goroutine is disabled except in the one test
// that proves it; the rest drive releaseTick by hand.

// autoReleaseConfig is the realistic fleet shape section 29 has
// to get right: alpha is the always-on default, beta is the
// wakeable gaming machine. The auto mode names only alpha (its
// default) and assigns no roles — but the scorer scores beta for
// every role and model-less request and may wake it for coder and
// heavy, so beta is active in auto and must release on auto ->
// home. In home beta is merely on-call by model prefix.
func autoReleaseConfig(alphaURL, betaURL string) string {
	return fmt.Sprintf(`
backends:
  alpha:
    url: %s
    dialect: openai
    default_model: m1
    tier: light
  beta:
    url: %s
    dialect: openai
    api_key: test-key
    mac: "AA:BB:CC:DD:EE:FF"
    default_model: m2
    model_prefixes: [m2]
    tier: heavy
    warm: [m2]
    max_context: 65536
roles:
  brain: m1
  coder: m2
  heavy: m2
default_mode: home
modes:
  home:
    default: alpha
    wake: false
  auto:
    default: alpha
    wake: true
    policy: auto
    auto:
      wake_for_roles: [coder, heavy]
  away:
    default: beta
    wake: true
    roles: {brain: alpha}
  dev:
    default: beta
    wake: true
    ttl: 1h
server:
  listen: 127.0.0.1:0
  state_file: STATEFILE
`, alphaURL, betaURL)
}

func releaseDispatcher(t *testing.T, cfgText string) *Dispatcher {
	t.Helper()
	d := warmDispatcher(t, cfgText)
	d.releases.kick = nil // tests drive the tick, unless proving the kick
	return d
}

func setMode(t *testing.T, d *Dispatcher, mode string) {
	t.Helper()
	if err := d.modes.Set(mode); err != nil {
		t.Fatal(err)
	}
}

func releaseEntries(d *Dispatcher) []activityEntry {
	var out []activityEntry
	for _, e := range d.activity.recent(activityCapacity) {
		if e.Kind == "release" {
			out = append(out, e)
		}
	}
	return out
}

func pendingCount(d *Dispatcher) int {
	d.releases.mu.Lock()
	defer d.releases.mu.Unlock()
	return len(d.releases.pending)
}

func TestModeActiveDefinition(t *testing.T) {
	d := releaseDispatcher(t, autoReleaseConfig("http://127.0.0.1:1", "http://127.0.0.1:1"))
	home, auto, away := d.cfg.Modes["home"], d.cfg.Modes["auto"], d.cfg.Modes["away"]
	if !d.cfg.modeActive(home, "alpha") || d.cfg.modeActive(home, "beta") {
		t.Fatal("home: alpha must be active and on-call-by-prefix beta must not be")
	}
	if !d.cfg.modeActive(away, "alpha") || !d.cfg.modeActive(away, "beta") {
		t.Fatal("away: role-assigned alpha and default beta must both be active")
	}
	// The auto scorer scores every backend for role and
	// model-less requests, so beta is active in auto even though
	// the mode names only alpha — and even with waking off,
	// because an up beta can still win.
	if !d.cfg.modeActive(auto, "alpha") || !d.cfg.modeActive(auto, "beta") {
		t.Fatal("auto: every configured backend must be active")
	}
	auto.Wake = false
	if !d.cfg.modeActive(auto, "beta") {
		t.Fatal("auto with wake off: an up beta can still be routed to, so it stays active")
	}
	if d.cfg.modeActive(auto, "ghost") {
		t.Fatal("an undefined backend is active in no mode")
	}
}

func TestReleaseAutoToHome(t *testing.T) {
	alpha := newFakeRouter(map[string]string{"m1": "loaded"})
	beta := newFakeRouter(map[string]string{"m2": "unloaded", "extra": "loaded", "cold": "unloaded"})
	alphaSrv := httptest.NewServer(alpha.handler())
	defer alphaSrv.Close()
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	d := releaseDispatcher(t, autoReleaseConfig(alphaSrv.URL, betaSrv.URL))

	// In auto, beta is active despite being neither default nor
	// role-assigned, so section 24 warms it.
	setMode(t, d, "auto")
	d.warmTick(time.Now())
	if got := beta.loadCalls(); len(got) != 1 || got[0] != "m2" {
		t.Fatalf("warm loads in auto = %v, want [m2]", got)
	}

	alphaHits := alpha.totalHits()
	setMode(t, d, "home")
	d.releaseTick()
	if got := beta.unloadCalls(); len(got) != 2 || got[0] != "extra" || got[1] != "m2" {
		t.Fatalf("unloads = %v, want every resident model [extra m2], not the cold one", got)
	}
	if alpha.totalHits() != alphaHits || len(alpha.unloadCalls()) != 0 {
		t.Fatal("alpha stayed active across auto -> home and must be untouched")
	}
	beta.mu.Lock()
	auths := append([]string(nil), beta.modelAuth...)
	beta.mu.Unlock()
	for _, a := range auths {
		if a != "Bearer test-key" {
			t.Fatalf("router call carried Authorization %q, want the backend API key", a)
		}
	}
	entries := releaseEntries(d)
	if len(entries) != 2 {
		t.Fatalf("release activity entries = %d, want one per model", len(entries))
	}
	for _, e := range entries {
		if e.Backend != "beta" || !strings.Contains(e.Detail, "auto -> home") {
			t.Fatalf("release entry = %+v, want beta and the mode transition", e)
		}
	}
	// Release is an admin event: no traffic statistic counts it.
	if rows := throughputSummary(d.activity.recent(activityCapacity))["by_backend_model"].([]map[string]any); len(rows) != 0 {
		t.Fatalf("throughput summary = %v, want release traffic excluded", rows)
	}
	if view := d.warmView()["beta"]; len(view.Models) != 1 || view.Models[0].Resident {
		t.Fatalf("warm view after release = %+v, want m2 no longer resident", view)
	}

	// The maintenance loop must not re-warm the released machine
	// in home: no traffic to beta at all.
	betaHits := beta.totalHits()
	d.warmTick(time.Now().Add(time.Minute))
	if beta.totalHits() != betaHits || len(beta.loadCalls()) != 1 {
		t.Fatal("warm loop touched beta in home after its release")
	}

	// Pass-through: an explicit request can still name a model on
	// the released backend, byte-identical; release substituted
	// and rerouted nothing.
	sent := `{"model":"extra","messages":[{"role":"user","content":"hello"}],"temperature":0}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(sent))
	req.Header.Set("X-Backend", "beta")
	rec := httptest.NewRecorder()
	d.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("explicit request after release: got %d (%s)", rec.Code, rec.Body)
	}
	beta.mu.Lock()
	bodies := append([][]byte(nil), beta.chatBodies...)
	beta.mu.Unlock()
	if len(bodies) != 1 || string(bodies[0]) != sent {
		t.Fatalf("backend received %q, want the client's bytes unchanged %q", bodies, sent)
	}
}

func TestReleaseDefersUntilDrained(t *testing.T) {
	beta := newFakeRouter(map[string]string{"m2": "loaded"})
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	d := releaseDispatcher(t, autoReleaseConfig("http://127.0.0.1:1", betaSrv.URL))
	setMode(t, d, "away")
	// A budgeted request the admission queue is holding: in the
	// registry as queued, deliberately absent from the section
	// 26 counter. It must still block the unload.
	id := d.now.add(inflightEntry{Requested: "coder", Served: "m2", Backend: "beta", Path: "/v1/chat/completions", Mode: "away"})
	setMode(t, d, "home")
	d.releaseTick()
	if beta.totalHits() != 0 {
		t.Fatal("release touched beta while a request was queued on it")
	}
	d.now.markGenerating(id)
	d.releaseTick()
	if beta.totalHits() != 0 {
		t.Fatal("release touched beta while a request was generating on it")
	}
	d.now.remove(id)
	d.releaseTick()
	if got := beta.unloadCalls(); len(got) != 1 || got[0] != "m2" {
		t.Fatalf("unloads after drain = %v, want [m2]", got)
	}
	if pendingCount(d) != 0 {
		t.Fatal("pending release survived its own success")
	}
}

func TestReleaseTrafficGateClosesTheRace(t *testing.T) {
	beta := newFakeRouter(map[string]string{"m2": "loaded"})
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	d := releaseDispatcher(t, autoReleaseConfig("http://127.0.0.1:1", betaSrv.URL))
	setMode(t, d, "away")
	setMode(t, d, "home")
	// A request that took the traffic gate after the registry
	// check would look like this: no registry entry visible to
	// the attempt, gate held. The try must fail and defer.
	gate := d.releases.trafficGate("beta")
	gate.RLock()
	d.releaseTick()
	if len(beta.unloadCalls()) != 0 || pendingCount(d) != 1 {
		t.Fatal("release unloaded, or dropped its pending entry, while the traffic gate was held")
	}
	gate.RUnlock()
	d.releaseTick()
	if got := beta.unloadCalls(); len(got) != 1 || got[0] != "m2" {
		t.Fatalf("unloads after the gate freed = %v, want [m2]", got)
	}
}

func TestReleaseFlipBackCancels(t *testing.T) {
	beta := newFakeRouter(map[string]string{"m2": "loaded"})
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	d := releaseDispatcher(t, autoReleaseConfig("http://127.0.0.1:1", betaSrv.URL))
	setMode(t, d, "auto")
	id := d.now.add(inflightEntry{Requested: "coder", Served: "m2", Backend: "beta", Mode: "auto"})
	setMode(t, d, "home")
	d.releaseTick() // deferred: traffic has not drained
	setMode(t, d, "auto")
	d.now.remove(id)
	d.releaseTick()
	d.warmTick(time.Now())
	if len(beta.unloadCalls()) != 0 || pendingCount(d) != 0 {
		t.Fatal("a flip back before the drain must cancel the release outright")
	}
}

func TestReleaseUnreachableNeverWakes(t *testing.T) {
	d := releaseDispatcher(t, autoReleaseConfig("http://127.0.0.1:1", "http://127.0.0.1:1"))
	var sent []string
	old := sendMagicFn
	sendMagicFn = func(mac string, broadcasts []string) error {
		sent = append(sent, mac)
		return nil
	}
	defer func() { sendMagicFn = old }()
	setMode(t, d, "auto")
	setMode(t, d, "home")
	d.releaseTick()
	if len(sent) != 0 {
		t.Fatalf("release sent wake packets %v, want none — never wake to free", sent)
	}
	if pendingCount(d) != 0 || len(releaseEntries(d)) != 0 {
		t.Fatal("an unreachable exiting backend is skipped silently and not retried")
	}
}

func TestReleaseOptOut(t *testing.T) {
	beta := newFakeRouter(map[string]string{"m2": "loaded"})
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	cfg := strings.Replace(autoReleaseConfig("http://127.0.0.1:1", betaSrv.URL),
		"    max_context: 65536\n", "    max_context: 65536\n    release_on_mode_exit: false\n", 1)
	d := releaseDispatcher(t, cfg)
	setMode(t, d, "auto")
	setMode(t, d, "home")
	d.releaseTick()
	if beta.totalHits() != 0 || pendingCount(d) != 0 {
		t.Fatal("release_on_mode_exit: false must leave the backend entirely alone")
	}
}

func TestReleaseNonRouterNotedOncePerExit(t *testing.T) {
	t.Run("ollama dialect", func(t *testing.T) {
		cfg := strings.Replace(autoReleaseConfig("http://127.0.0.1:1", "http://127.0.0.1:1"),
			"    dialect: openai\n    api_key: test-key\n", "", 1)
		cfg = strings.Replace(cfg, "    warm: [m2]\n", "", 1) // warm is router-only
		d := releaseDispatcher(t, cfg)
		setMode(t, d, "away")
		setMode(t, d, "home")
		d.releaseTick()
		d.releaseTick()
		if got := releaseEntries(d); len(got) != 1 || !strings.Contains(got[0].Detail, "unsupported") {
			t.Fatalf("release entries = %+v, want exactly one unsupported note", got)
		}
	})
	t.Run("openai but not a router", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				_, _ = w.Write([]byte(`{"status":"ok"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()
		d := releaseDispatcher(t, autoReleaseConfig("http://127.0.0.1:1", srv.URL))
		setMode(t, d, "away")
		setMode(t, d, "home")
		d.releaseTick()
		d.releaseTick()
		if got := releaseEntries(d); len(got) != 1 || !strings.Contains(got[0].Detail, "unsupported") {
			t.Fatalf("release entries = %+v, want exactly one unsupported note", got)
		}
		if pendingCount(d) != 0 {
			t.Fatal("a non-router pending entry survived to be noted again next tick")
		}
	})
}

func TestReleaseGroupedBackend(t *testing.T) {
	beta := newFakeRouter(map[string]string{"m2": "loaded"})
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	cfg := fmt.Sprintf(`
backends:
  alpha:
    url: http://127.0.0.1:1
    dialect: openai
    default_model: m1
  beta:
    url: %s
    dialect: openai
    default_model: m2
    group: gpu
    agent_url: http://127.0.0.1:1
    agent_name: llama
  gamma:
    url: http://127.0.0.1:1
    default_model: m3
    group: gpu
    agent_url: http://127.0.0.1:1
    agent_name: ollama
roles:
  brain: m1
default_mode: home
modes:
  home: {default: alpha}
  away: {default: beta, roles: {brain: alpha}}
server:
  listen: 127.0.0.1:0
  state_file: STATEFILE
`, betaSrv.URL)
	d := releaseDispatcher(t, cfg)
	setMode(t, d, "away")
	setMode(t, d, "home")
	d.releaseTick()
	if got := beta.unloadCalls(); len(got) != 1 || got[0] != "m2" {
		t.Fatalf("grouped unloads = %v, want [m2] — group membership is no exemption", got)
	}
}

func TestReleaseDevTTLExpiry(t *testing.T) {
	beta := newFakeRouter(map[string]string{"m2": "loaded"})
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	d := releaseDispatcher(t, autoReleaseConfig("http://127.0.0.1:1", betaSrv.URL))
	setMode(t, d, "dev")
	raw, _ := json.Marshal(ModeState{Mode: "dev", SetAt: time.Now().Add(-2 * time.Hour)})
	if err := os.WriteFile(d.modes.store.path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if name, _ := d.modes.Current(); name != "home" {
		t.Fatalf("expired dev resolved to %s, want home", name)
	}
	d.releaseTick()
	if got := beta.unloadCalls(); len(got) != 1 || got[0] != "m2" {
		t.Fatalf("unloads after TTL expiry = %v, want [m2]", got)
	}
	if got := releaseEntries(d); len(got) != 1 || !strings.Contains(got[0].Detail, "dev -> home") {
		t.Fatalf("release entries = %+v, want the dev -> home transition", got)
	}
}

func TestReleaseStartupReleasesNothing(t *testing.T) {
	beta := newFakeRouter(map[string]string{"m2": "loaded"})
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	dir := t.TempDir()
	state := filepath.Join(dir, "mode.json")
	raw, _ := json.Marshal(ModeState{Mode: "dev", SetAt: time.Now().Add(-2 * time.Hour)})
	if err := os.WriteFile(state, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfgText := strings.Replace(autoReleaseConfig("http://127.0.0.1:1", betaSrv.URL), "STATEFILE", state, 1)
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(cfg)
	d.releases.kick = nil
	if name, _ := d.modes.Current(); name != "home" {
		t.Fatalf("starting mode = %s, want the TTL fallback home", name)
	}
	d.releaseTick()
	if beta.totalHits() != 0 {
		t.Fatal("startup must not release, even for a TTL that expired while down")
	}
}

func TestReleaseImmediateAttemptAndLoadingDefer(t *testing.T) {
	beta := newFakeRouter(map[string]string{"m2": "loading"})
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	d := releaseDispatcher(t, autoReleaseConfig("http://127.0.0.1:1", betaSrv.URL))
	setMode(t, d, "away")
	setMode(t, d, "home")
	d.releaseTick()
	if len(beta.unloadCalls()) != 0 || pendingCount(d) != 1 {
		t.Fatal("a loading model must defer the release, not be interrupted or dropped")
	}
	beta.setStatus("m2", "loaded")
	d.releaseTick()
	if got := beta.unloadCalls(); len(got) != 1 {
		t.Fatalf("unloads once the load landed = %v, want [m2]", got)
	}

	// The switch itself queues an immediate attempt: with the
	// production kick installed, no manual tick is needed.
	beta.setStatus("m2", "loaded")
	d.releases.kick = func() { go d.releaseTick() }
	setMode(t, d, "away")
	setMode(t, d, "home")
	deadline := time.Now().Add(2 * time.Second)
	for len(beta.unloadCalls()) != 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := beta.unloadCalls(); len(got) != 2 {
		t.Fatalf("unloads after a kicked switch = %v, want the immediate attempt to have run", got)
	}
}

func TestReleaseConcurrentTicksUnloadOnce(t *testing.T) {
	beta := newFakeRouter(map[string]string{"m2": "loaded", "extra": "loaded"})
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	d := releaseDispatcher(t, autoReleaseConfig("http://127.0.0.1:1", betaSrv.URL))
	setMode(t, d, "away")
	setMode(t, d, "home")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.releaseTick()
		}()
	}
	wg.Wait()
	if got := beta.unloadCalls(); len(got) != 2 {
		t.Fatalf("unloads under concurrent ticks = %v, want each model exactly once", got)
	}
}

func TestReleaseOptOutSettingsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfgText := strings.Replace(autoReleaseConfig("http://127.0.0.1:1", "http://127.0.0.1:1"),
		"    max_context: 65536\n", "    max_context: 65536\n    release_on_mode_exit: false\n", 1)
	cfgText = strings.Replace(cfgText, "STATEFILE", filepath.Join(dir, "mode.json"), 1)
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Backends["beta"].ReleaseOnModeExit == nil || *cfg.Backends["beta"].ReleaseOnModeExit {
		t.Fatal("explicit false did not parse as a non-nil false")
	}
	if cfg.Backends["alpha"].ReleaseOnModeExit != nil {
		t.Fatal("absent opt-out must stay nil, distinct from false")
	}
	d := NewDispatcher(cfg)
	cfgPath := filepath.Join(dir, "dispatcher.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o644); err != nil {
		t.Fatal(err)
	}
	d.cfgPath = cfgPath

	rec := doReq(t, d, "GET", "/admin/settings", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET settings: got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"release_on_mode_exit":false`) {
		t.Fatal("settings document dropped the explicit false")
	}
	var got struct {
		Settings settingsDoc `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"settings": got.Settings, "renames": map[string]string{}})
	rec = doReq(t, d, "PUT", "/admin/settings", "", string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings: got %d (%s)", rec.Code, rec.Body.String())
	}
	saved, err := d.loadSavedConfig()
	if err != nil {
		t.Fatal(err)
	}
	if saved.Backends["beta"].ReleaseOnModeExit == nil || *saved.Backends["beta"].ReleaseOnModeExit {
		t.Fatal("a console save lost release_on_mode_exit: false")
	}
	if saved.Backends["alpha"].ReleaseOnModeExit != nil {
		t.Fatal("a console save invented an opt-out value where the file had none")
	}
}
