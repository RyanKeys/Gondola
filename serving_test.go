package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Section 28 tests: preset rendering (golden), config validation,
// drift computation (including the train-cap rule and launch-flag
// inheritance), spawn-argument and overflow-body parsing, the
// apply cycle against a fake router and agent, rollback on a bad
// parameter, manual-tier staging, and the pass-through guard — an
// apply cycle never rewrites or substitutes a named model.

func servingCfgText(t *testing.T, backendBody string) string {
	t.Helper()
	return strings.Replace(`
backends:
  box:
`+backendBody+`
roles:
  coder: qwen3-coder-30b
default_mode: home
modes:
  home:
    default: box
server:
  listen: 127.0.0.1:0
  state_file: %s
`, "%s", filepath.Join(t.TempDir(), "mode.json"), 1)
}

func TestServingPresetGolden(t *testing.T) {
	cfg, err := parseConfig([]byte(servingCfgText(t, `
    url: http://10.0.0.80:11437
    default_model: qwen3-8b
    dialect: openai
    agent_url: http://10.0.0.80:8090
    agent_token: tok
    serving:
      tier: auto
      preset_path: /home/ryan/llama-models/presets.ini
      expected_min_ctx: 32768
      models:
        qwen3-8b:         { ctx-size: 65536, cache-type-k: q4_0, cache-type-v: q4_0, n-gpu-layers: 99 }
        qwen3-coder-30b:  { ctx-size: 32768, cache-type-k: q4_0, cache-type-v: q4_0, n-cpu-moe: 32 }
        qwen3-4b-instruct: { ctx-size: 65536, cache-type-k: q4_0, cache-type-v: q4_0, n-gpu-layers: 99 }
`)))
	if err != nil {
		t.Fatal(err)
	}
	got := renderServingPreset(cfg.Backends["box"].Serving)
	want, err := os.ReadFile(filepath.Join("testdata", "serving_preset_golden.ini"))
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("rendered preset differs from golden file:\n--- got ---\n%s--- want ---\n%s", got, want)
	}
	// Rendering is deterministic: a second render is byte-identical.
	if again := renderServingPreset(cfg.Backends["box"].Serving); again != got {
		t.Fatal("preset rendering is not deterministic")
	}
}

func TestServingValidation(t *testing.T) {
	base := `
    url: http://10.0.0.152:9931
    default_model: qwen3-14b
    dialect: openai
    serving:
      tier: manual
      preset_path: 'C:\llama-models\presets.ini'
      models:
        qwen3-14b: { ctx-size: 65536 }
`
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{"valid manual", base, ""},
		{"unknown parameter", strings.Replace(base, "ctx-size: 65536", "ctx-size: 65536, turbo-mode: 3", 1), `unknown parameter "turbo-mode"`},
		{"ctx below floor", strings.Replace(base, "ctx-size: 65536", "ctx-size: 512", 1), "below the 1024 floor"},
		{"non-integer ctx", strings.Replace(base, "ctx-size: 65536", "ctx-size: lots", 1), "must be an integer"},
		{"bad tier", strings.Replace(base, "tier: manual", "tier: psychic", 1), `tier "psychic"`},
		{"no preset path", strings.Replace(base, "      preset_path: 'C:\\llama-models\\presets.ini'\n", "", 1), "preset_path is required"},
		{"auto without agent", strings.Replace(base, "tier: manual", "tier: auto", 1), "requires agent_url"},
		{"serving on ollama", strings.Replace(base, "dialect: openai", "dialect: ollama", 1), "requires the openai dialect"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfig([]byte(servingCfgText(t, tc.body)))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("valid config rejected: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("config accepted, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tc.wantErr)
			}
			if !strings.Contains(err.Error(), `"box"`) {
				t.Fatalf("error %q does not name the backend", err)
			}
		})
	}
}

func TestServingDriftComputation(t *testing.T) {
	desired := map[string]string{"ctx-size": "65536", "n-cpu-moe": "32"}
	cases := []struct {
		name      string
		observed  map[string]string
		loaded    bool
		trainCtx  int
		minCtx    int
		wantDrift bool
	}{
		{"exact match", map[string]string{"ctx-size": "65536", "n-cpu-moe": "32"}, true, 262144, 32768, false},
		{"ctx mismatch", map[string]string{"ctx-size": "4096", "n-cpu-moe": "32"}, true, 262144, 32768, true},
		{"missing param", map[string]string{"ctx-size": "65536"}, true, 262144, 0, true},
		{"unloaded asserts nothing", map[string]string{}, false, 262144, 32768, false},
		// Train-cap rule (28.10): desired 65536, cap 40960,
		// observed 40960 is satisfied, not drift.
		{"train cap satisfies", map[string]string{"ctx-size": "40960", "n-cpu-moe": "32"}, true, 40960, 32768, false},
		{"below train cap still drifts", map[string]string{"ctx-size": "8192", "n-cpu-moe": "32"}, true, 40960, 0, true},
		// expected_min_ctx floor: params match a lowered desire
		// but the fleet floor is not met.
		{"below expected min", map[string]string{"ctx-size": "65536", "n-cpu-moe": "32"}, true, 262144, 131072, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drift, details := computeModelDrift(desired, tc.observed, tc.loaded, tc.trainCtx, tc.minCtx)
			if drift != tc.wantDrift {
				t.Fatalf("drift = %v, want %v (details: %v)", drift, tc.wantDrift, details)
			}
			if drift && len(details) == 0 {
				t.Fatal("drift reported without details")
			}
		})
	}
	// The lowered-desire case: desired ctx 4096 is met exactly,
	// but the backend floor (65536) is not — drift by the floor.
	drift, details := computeModelDrift(
		map[string]string{"ctx-size": "4096"},
		map[string]string{"ctx-size": "4096"}, true, 262144, 65536)
	if !drift || len(details) != 1 || !strings.Contains(details[0], "expected_min_ctx") {
		t.Fatalf("floor drift not detected: %v %v", drift, details)
	}
}

func TestParseSpawnArgs(t *testing.T) {
	// A router child command line, JARVIS-shaped, with the
	// context inherited from the router's own launch flags:
	// -c 65536 on the child satisfies a 65536 desire (28.5).
	args := []string{`C:\Users\rkeys\AppData\Local\Microsoft\WindowsApps\llama.exe`, "serve",
		"--host", "127.0.0.1", "--log-colors", "on", "--port", "0",
		"--alias", "qwen3-14b", "--model", `C:\llama-models\qwen3-14b.gguf`,
		"-c", "65536", "--cache-type-k", "q4_0"}
	observed := parseSpawnArgs(args)
	if observed["ctx-size"] != "65536" {
		t.Fatalf("ctx-size = %q, want 65536 (full args: %v)", observed["ctx-size"], args)
	}
	if observed["cache-type-k"] != "q4_0" {
		t.Fatalf("cache-type-k = %q", observed["cache-type-k"])
	}
	if drift, details := computeModelDrift(
		map[string]string{"ctx-size": "65536", "cache-type-k": "q4_0"},
		observed, true, 40960, 65536); drift {
		t.Fatalf("launch-flag inheritance should satisfy desired, got drift: %v", details)
	}
	// --key=value form and the ngl alias.
	observed = parseSpawnArgs([]string{"llama-server", "--ctx-size=32768", "--ngl", "99", "--n-cpu-moe", "32"})
	if observed["ctx-size"] != "32768" || observed["n-gpu-layers"] != "99" || observed["n-cpu-moe"] != "32" {
		t.Fatalf("unexpected parse: %v", observed)
	}
}

func TestParseExceedCtx(t *testing.T) {
	// The recorded 2026-12-03 error body (Hermes's log, via the
	// router): JSON n_ctx, plus the message-text fallback.
	body := []byte(`{"error":{"code":400,"message":"request (24807 tokens) exceeds the available context size (4096 tokens), try increasing it","type":"exceed_context_size_error","n_prompt_tokens":24807,"n_ctx":4096}}`)
	if n, ok := parseExceedCtx(body); !ok || n != 4096 {
		t.Fatalf("parseExceedCtx = %d, %v; want 4096, true", n, ok)
	}
	// Text-only form (no n_ctx field).
	body = []byte(`{"error":{"message":"the request exceeds the available context size (9984 tokens), try increasing it"}}`)
	if n, ok := parseExceedCtx(body); !ok || n != 9984 {
		t.Fatalf("parseExceedCtx text = %d, %v; want 9984, true", n, ok)
	}
	// An ordinary response is not an overflow.
	if _, ok := parseExceedCtx([]byte(`{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":10}}`)); ok {
		t.Fatal("non-overflow body parsed as overflow")
	}
}

// --- fake router + agent for the apply cycle ---

// fakeServingHost is a llama.cpp router and a §25 agent in one
// shared state: the agent records preset writes; the router
// "spawns" a model with the arguments its last written preset
// prescribes, so gondola's readback verifies against what the
// agent actually received.
type fakeServingHost struct {
	mu         sync.Mutex
	writes     []string
	preset     string
	loaded     bool
	spawnShift int // when nonzero, spawned ctx is divided by this (a bad spawn)
	chatModel  string
	chatCalls  int
}

func (f *fakeServingHost) currentArgs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	args := []string{"llama-server", "--host", "127.0.0.1", "--port", "0", "--alias", "qwen3-coder-30b"}
	inSection := false
	for _, line := range strings.Split(f.preset, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inSection = line == "[qwen3-coder-30b]"
			continue
		}
		if !inSection {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "ctx-size" && f.spawnShift > 0 {
			if n, err := strconv.Atoi(v); err == nil {
				v = strconv.Itoa(n / f.spawnShift)
			}
		}
		args = append(args, "--"+k, v)
	}
	return args
}

func (f *fakeServingHost) agentServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/preset" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet {
			f.mu.Lock()
			cur := f.preset
			f.mu.Unlock()
			_, _ = w.Write([]byte(cur))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.writes = append(f.writes, string(raw))
		f.preset = string(raw)
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
}

func (f *fakeServingHost) routerServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case r.URL.Path == "/models" || r.URL.Path == "/v1/models":
			f.mu.Lock()
			loaded := f.loaded
			f.mu.Unlock()
			value := "unloaded"
			var args []string
			if loaded {
				value = "loaded"
				args = f.currentArgs()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []any{map[string]any{
					"id":             "qwen3-coder-30b",
					"context_length": 262144,
					"status":         map[string]any{"value": value, "args": args},
				}},
			})
		case r.URL.Path == "/models/unload":
			f.mu.Lock()
			f.loaded = false
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.URL.Path == "/models/load":
			f.mu.Lock()
			f.loaded = true
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.URL.Path == "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &body)
			f.mu.Lock()
			f.chatModel = body.Model
			f.chatCalls++
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"content": "ok"}}},
				"usage":   map[string]any{"prompt_tokens": 3, "completion_tokens": 1},
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

func servingDispatcher(t *testing.T, routerURL, agentURL string) *Dispatcher {
	t.Helper()
	cfg, err := parseConfig([]byte(servingCfgText(t, `
    url: `+routerURL+`
    default_model: qwen3-coder-30b
    dialect: openai
    agent_url: `+agentURL+`
    agent_token: tok
    serving:
      tier: auto
      preset_path: /home/ryan/llama-models/presets.ini
      expected_min_ctx: 32768
      models:
        qwen3-coder-30b: { ctx-size: 65536, n-cpu-moe: 32 }
`)))
	if err != nil {
		t.Fatal(err)
	}
	return NewDispatcher(cfg)
}

// seedAppliedAs moves the tracker's believed-on-host state back
// to an older desired, so an apply has something to change.
func seedAppliedAs(t *testing.T, d *Dispatcher, ctxSize string) {
	t.Helper()
	st := d.serving.state("box")
	st.mu.Lock()
	defer st.mu.Unlock()
	old := map[string]map[string]string{
		"qwen3-coder-30b": {"ctx-size": ctxSize, "n-cpu-moe": "32"},
	}
	st.appliedDesired = old
	st.lastApplied = renderPresetFromDesired(old)
}

func TestServingApplyCycleAndPassThrough(t *testing.T) {
	host := &fakeServingHost{}
	agent := host.agentServer(t)
	defer agent.Close()
	router := host.routerServer(t)
	defer router.Close()
	d := servingDispatcher(t, router.URL, agent.URL)
	seedAppliedAs(t, d, "4096")

	res, err := d.applyServing("box", true)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(res.Changed) != 1 || res.Changed[0] != "qwen3-coder-30b" {
		t.Fatalf("changed = %v", res.Changed)
	}
	if len(res.Verified) != 1 {
		t.Fatalf("verified = %v", res.Verified)
	}
	host.mu.Lock()
	writes := append([]string(nil), host.writes...)
	host.mu.Unlock()
	if len(writes) != 1 || !strings.Contains(writes[0], "ctx-size = 65536") {
		t.Fatalf("agent writes = %v", writes)
	}
	// Observed state after the apply: loaded, no drift.
	d.refreshServing("box", true)
	view := d.servingView("box")
	if view.Drift {
		t.Fatalf("drift after verified apply: %+v", view.Models)
	}

	// Pass-through guard: after the whole apply cycle, a request
	// naming a model explicitly reaches the backend with that
	// exact name — serving never rewrites or substitutes it.
	handler := d.Routes()
	for _, model := range []string{"qwen3-coder-30b", "some-unmanaged-model"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"x"}]}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("named model %q: status %d, body %s", model, rec.Code, rec.Body.String())
		}
		host.mu.Lock()
		got := host.chatModel
		host.mu.Unlock()
		if got != model {
			t.Fatalf("named model %q arrived at the backend as %q", model, got)
		}
	}
}

func TestServingApplyBadParamRollsBack(t *testing.T) {
	host := &fakeServingHost{spawnShift: 64} // spawns at desired/64: verification must fail
	agent := host.agentServer(t)
	defer agent.Close()
	router := host.routerServer(t)
	defer router.Close()
	d := servingDispatcher(t, router.URL, agent.URL)
	seedAppliedAs(t, d, "4096")

	_, err := d.applyServing("box", true)
	if err == nil {
		t.Fatal("apply with a bad spawn should fail verification")
	}
	if !strings.Contains(err.Error(), "verification failed") {
		t.Fatalf("error = %v", err)
	}
	host.mu.Lock()
	writes := append([]string(nil), host.writes...)
	loaded := host.loaded
	host.mu.Unlock()
	// Two writes: the new preset, then the rollback restore of
	// the previous one. The model is serving again on the old
	// parameters (4096 survives the shift at 4096/64 in the fake
	// only as a spawn artifact; what matters is the restore).
	if len(writes) != 2 {
		t.Fatalf("agent writes = %d, want 2 (apply + rollback)", len(writes))
	}
	if !strings.Contains(writes[1], "ctx-size = 4096") {
		t.Fatalf("rollback write = %q, want the previous preset", writes[1])
	}
	if !loaded {
		t.Fatal("model not serving after rollback")
	}
}

// The passive overflow signal (28.7) persists as its own
// field, outranks the spawn args it was recorded against, and
// retires when the model respawns with different args.
func TestServingOverflowSignalPersistence(t *testing.T) {
	var mu sync.Mutex
	argsCtx := 8192
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := argsCtx
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []any{map[string]any{
				"id":             "qwen3-coder-30b",
				"context_length": 262144,
				"status": map[string]any{"value": "loaded", "args": []string{
					"llama-server", "--ctx-size", strconv.Itoa(n), "--n-cpu-moe", "32",
				}},
			}},
		})
	}))
	defer router.Close()
	agent := (&fakeServingHost{}).agentServer(t)
	defer agent.Close()
	d := servingDispatcher(t, router.URL, agent.URL)

	d.refreshServing("box", true)
	d.recordServingCtx("box", "qwen3-coder-30b", 4096)
	d.refreshServing("box", true)
	view := d.servingView("box")
	if len(view.Models) != 1 {
		t.Fatalf("want 1 model in view, got %d", len(view.Models))
	}
	mv := view.Models[0]
	if mv.LastOverflowCtx != 4096 || mv.LastOverflowAt == "" {
		t.Fatalf("overflow signal not persisted in view: %+v", mv)
	}
	if mv.ObservedCtx != 4096 {
		t.Fatalf("overflow should outrank spawn args: observed_ctx=%d, want 4096", mv.ObservedCtx)
	}

	// Respawn with different args retires the signal.
	mu.Lock()
	argsCtx = 65536
	mu.Unlock()
	d.refreshServing("box", true)
	mv = d.servingView("box").Models[0]
	if mv.LastOverflowCtx != 0 {
		t.Fatalf("overflow should retire after respawn with new args, still %d", mv.LastOverflowCtx)
	}
	if mv.ObservedCtx != 65536 || mv.Drift {
		t.Fatalf("after respawn: observed_ctx=%d drift=%v (%v), want 65536/no drift", mv.ObservedCtx, mv.Drift, mv.DriftDetails)
	}
}

func TestServingManualStaging(t *testing.T) {
	cfg, err := parseConfig([]byte(servingCfgText(t, `
    url: http://10.0.0.152:9931
    default_model: qwen3-14b
    dialect: openai
    serving:
      tier: manual
      preset_path: 'C:\llama-models\presets.ini'
      expected_min_ctx: 65536
      models:
        qwen3-14b: { ctx-size: 65536 }
        qwen3-coder-30b: { ctx-size: 65536, n-cpu-moe: 24 }
`)))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(cfg)
	res, err := d.applyServing("box", false)
	if err != nil {
		t.Fatalf("manual apply: %v", err)
	}
	if !res.Staged {
		t.Fatal("manual apply did not stage")
	}
	if !strings.Contains(res.Preset, "[qwen3-coder-30b]") || !strings.Contains(res.Preset, "n-cpu-moe = 24") {
		t.Fatalf("staged preset:\n%s", res.Preset)
	}
	if !strings.Contains(res.LaunchLine, "--models-preset") || !strings.Contains(res.LaunchLine, `C:\llama-models\presets.ini`) {
		t.Fatalf("launch line = %q", res.LaunchLine)
	}
	view := d.servingView("box")
	if !view.Staged || view.Verified {
		t.Fatalf("view staged=%v verified=%v", view.Staged, view.Verified)
	}
}
