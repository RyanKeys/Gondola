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
	"time"
)

// Section 24 tests. The fake backend is a llama.cpp router: it
// serves /health, reports per-model status at GET /models, and
// flips a model to loaded on POST /models/load. Every hit is
// counted, so "no traffic at all" is an assertion, not a hope.

// fakeRouter is a programmable llama.cpp router stand-in.
type fakeRouter struct {
	mu           sync.Mutex
	models       map[string]string // id -> status value
	loads        []string          // models POSTed to /models/load
	unloads      []string          // models POSTed to /models/unload (section 29)
	modelAuth    []string          // Authorization headers seen on /models* calls
	hits         map[string]int    // method+path -> count
	chatBodies   [][]byte          // raw bodies seen at /v1/chat/completions
	loadNoop     bool              // load returns 200 but never flips status
	loadBlock    chan struct{}     // when set, the load handler waits on it
	loadEntered  chan struct{}     // closed when a blocking load starts
	loadLagReads int               // /models reads that still report unloaded after a load
	lag          map[string]int    // per-model remaining lagging reads
}

func newFakeRouter(models map[string]string) *fakeRouter {
	return &fakeRouter{models: models, hits: map[string]int{}}
}

func (f *fakeRouter) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits[r.Method+" "+r.URL.Path]++
		if strings.HasPrefix(r.URL.Path, "/models") {
			f.modelAuth = append(f.modelAuth, r.Header.Get("Authorization"))
		}
		f.mu.Unlock()
		switch {
		case r.URL.Path == "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case r.URL.Path == "/models" && r.Method == http.MethodGet:
			f.mu.Lock()
			data := []map[string]any{}
			for id, value := range f.models {
				if f.lag[id] > 0 {
					// A load landed but the registry has not
					// caught up: report unloaded for this read.
					value = "unloaded"
					f.lag[id]--
					if f.lag[id] == 0 {
						f.models[id] = "loaded"
					}
				}
				data = append(data, map[string]any{
					"id":     id,
					"status": map[string]any{"value": value},
				})
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case r.URL.Path == "/models/load" && r.Method == http.MethodPost:
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.loads = append(f.loads, body.Model)
			f.mu.Unlock()
			if f.loadBlock != nil {
				close(f.loadEntered)
				<-f.loadBlock
			}
			f.mu.Lock()
			if !f.loadNoop {
				if f.loadLagReads > 0 {
					if f.lag == nil {
						f.lag = map[string]int{}
					}
					f.lag[body.Model] = f.loadLagReads
				} else {
					f.models[body.Model] = "loaded"
				}
			}
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.URL.Path == "/models/unload" && r.Method == http.MethodPost:
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.unloads = append(f.unloads, body.Model)
			f.models[body.Model] = "unloaded"
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.URL.Path == "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.chatBodies = append(f.chatBodies, raw)
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"content": "ok"}}},
				"usage":   map[string]any{"prompt_tokens": 3, "completion_tokens": 1},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func (f *fakeRouter) loadCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.loads...)
}

func (f *fakeRouter) unloadCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.unloads...)
}

func (f *fakeRouter) totalHits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.hits {
		n += c
	}
	return n
}

func (f *fakeRouter) setStatus(id, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.models[id] = value
}

// warmDispatcher builds a dispatcher from config text with two
// %s slots: backend URLs are substituted by the caller via
// warmConfig, so this helper only handles the state file.
func warmDispatcher(t *testing.T, cfgText string) *Dispatcher {
	t.Helper()
	cfgText = strings.Replace(cfgText, "STATEFILE",
		filepath.Join(t.TempDir(), "mode.json"), 1)
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(cfg)
	// Tests drive maintenance ticks by hand; the section 29
	// immediate-attempt goroutine has its own test.
	d.releases.kick = nil
	return d
}

// twoRouterConfig: alpha is home's default, beta is ignored in
// home (its model_prefixes make it merely on-call, which section
// 24.6 does not warm) and away's default, with alpha
// role-assigned there. Both have warm lists.
func twoRouterConfig(alphaURL, betaURL string) string {
	return `
backends:
  alpha:
    url: ` + alphaURL + `
    dialect: openai
    default_model: m1
    warm: [m1]
  beta:
    url: ` + betaURL + `
    dialect: openai
    default_model: m2
    model_prefixes: [m2]
    warm: [m2]
roles:
  brain: m1
default_mode: home
modes:
  home:
    default: alpha
  away:
    default: beta
    roles: {brain: alpha}
server:
  listen: 127.0.0.1:0
  state_file: STATEFILE
`
}

func TestWarmConfigValidation(t *testing.T) {
	base := func(warmLine, dialect string) string {
		return `
backends:
  a:
    url: http://127.0.0.1:9
    dialect: ` + dialect + `
    default_model: m1
    warm: ` + warmLine + `
roles:
  brain: m1
default_mode: home
modes:
  home:
    default: a
server:
  listen: 127.0.0.1:0
  state_file: STATEFILE
`
	}
	cases := []struct {
		name    string
		cfg     string
		wantErr string // substring; "" means valid
	}{
		{"valid", base("[m1, m2]", "openai"), ""},
		{"absent", strings.Replace(base("[m1]", "openai"), "    warm: [m1]\n", "", 1), ""},
		{"duplicate", base("[m1, m1]", "openai"), "twice"},
		{"empty entry", base("[m1, \"\"]", "openai"), "must not be empty"},
		{"ollama backend", base("[m1]", "ollama"), "warm residency requires"},
		{"default dialect is ollama", base("[m1]", ""), "warm residency requires"},
		{"non-list", base("m1", "openai"), ""}, // yaml type error; only failure matters
	}
	for _, tc := range cases {
		cfgText := strings.Replace(tc.cfg, "STATEFILE",
			filepath.Join(t.TempDir(), "mode.json"), 1)
		_, err := parseConfig([]byte(cfgText))
		switch {
		case tc.name == "non-list":
			if err == nil {
				t.Errorf("%s: scalar warm parsed without error, want a startup error", tc.name)
			}
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: error %v, want it to mention %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestWarmLoadsColdModelOnce(t *testing.T) {
	router := newFakeRouter(map[string]string{"m1": "unloaded", "other": "loaded"})
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	d := warmDispatcher(t, twoRouterConfig(srv.URL, "http://127.0.0.1:1"))
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	d.warmTick(now)
	if got := router.loadCalls(); len(got) != 1 || got[0] != "m1" {
		t.Fatalf("loads = %v, want exactly [m1]", got)
	}
	view := d.warmView()["alpha"]
	if len(view.Models) != 1 || !view.Models[0].Resident {
		t.Fatalf("warm view after load: %+v, want m1 resident", view)
	}
	if view.Models[0].LastAsserted == nil || !view.Models[0].LastAsserted.Equal(now) {
		t.Fatalf("last_asserted = %v, want %v", view.Models[0].LastAsserted, now)
	}
	// A second pass over a resident model issues no load and no
	// generation-shaped traffic of any kind.
	d.warmTick(now.Add(time.Minute))
	if got := router.loadCalls(); len(got) != 1 {
		t.Fatalf("loads after second pass = %v, want still [m1]", got)
	}
	for key := range router.hits {
		if key != "GET /health" && key != "GET /models" && key != "POST /models/load" {
			t.Fatalf("warm traffic touched unexpected endpoint %s", key)
		}
	}
}

func TestWarmEligibilityFollowsMode(t *testing.T) {
	alpha := newFakeRouter(map[string]string{"m1": "unloaded"})
	beta := newFakeRouter(map[string]string{"m2": "unloaded"})
	alphaSrv := httptest.NewServer(alpha.handler())
	defer alphaSrv.Close()
	betaSrv := httptest.NewServer(beta.handler())
	defer betaSrv.Close()
	d := warmDispatcher(t, twoRouterConfig(alphaSrv.URL, betaSrv.URL))
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	// Home: alpha is the default (eligible), beta is on-call
	// only (not eligible) and must receive no traffic at all.
	d.warmTick(now)
	if beta.totalHits() != 0 {
		t.Fatalf("mode-ignored beta received %d hits, want 0", beta.totalHits())
	}
	if got := alpha.loadCalls(); len(got) != 1 {
		t.Fatalf("alpha loads = %v, want [m1]", got)
	}

	// Away: beta becomes the default, alpha stays eligible via
	// the brain role. Eligibility follows the mode change with
	// no restart.
	if err := d.modes.Set("away"); err != nil {
		t.Fatal(err)
	}
	d.warmTick(now.Add(time.Minute))
	if got := beta.loadCalls(); len(got) != 1 || got[0] != "m2" {
		t.Fatalf("beta loads after mode change = %v, want [m2]", got)
	}

	// Back home with beta's model evicted: the first pass runs
	// section 29's mode-exit release check (nothing resident to
	// unload), and after that beta is ignored again and draws
	// nothing new — warming never re-warms a released machine.
	if err := d.modes.Set("home"); err != nil {
		t.Fatal(err)
	}
	beta.setStatus("m2", "unloaded")
	d.warmTick(now.Add(2 * time.Minute))
	if got := beta.unloadCalls(); len(got) != 0 {
		t.Fatalf("beta unloads = %v, want none for an already-evicted model", got)
	}
	before := beta.totalHits()
	d.warmTick(now.Add(3 * time.Minute))
	if beta.totalHits() != before {
		t.Fatalf("beta received traffic after returning to home mode: %d -> %d hits", before, beta.totalHits())
	}
	if got := beta.loadCalls(); len(got) != 1 {
		t.Fatalf("beta loads = %v, want no reload while ignored", got)
	}
}

func TestWarmNeverWakes(t *testing.T) {
	cfgText := `
backends:
  down:
    url: http://127.0.0.1:1
    dialect: openai
    default_model: m1
    mac: "AA:BB:CC:DD:EE:01"
    warm: [m1]
roles:
  brain: m1
default_mode: home
modes:
  home:
    default: down
    wake: true
server:
  listen: 127.0.0.1:0
  state_file: STATEFILE
`
	d := warmDispatcher(t, cfgText)
	var sent []string
	old := sendMagicFn
	sendMagicFn = func(mac string, broadcasts []string) error {
		sent = append(sent, mac)
		return nil
	}
	defer func() { sendMagicFn = old }()

	d.warmTick(time.Now())
	if len(sent) != 0 {
		t.Fatalf("warm pass sent wake packets %v, want none", sent)
	}
	// The skip is silent: no error is recorded for a down backend.
	if view := d.warmView()["down"]; len(view.Models) == 1 && view.Models[0].LastError != "" {
		t.Fatalf("down backend recorded error %q, want silent skip", view.Models[0].LastError)
	}
}

func TestWarmInflightSkip(t *testing.T) {
	router := newFakeRouter(map[string]string{"m1": "unloaded"})
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	d := warmDispatcher(t, twoRouterConfig(srv.URL, "http://127.0.0.1:1"))
	now := time.Now()

	d.inflight.inc("alpha")
	d.warmTick(now)
	if router.totalHits() != 0 {
		t.Fatalf("in-flight backend received %d warm hits, want 0", router.totalHits())
	}
	d.inflight.dec("alpha")
	d.warmTick(now)
	if got := router.loadCalls(); len(got) != 1 {
		t.Fatalf("loads after in-flight drained = %v, want [m1]", got)
	}
}

func TestWarmTrafficGuard(t *testing.T) {
	router := newFakeRouter(map[string]string{"m1": "unloaded"})
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	d := warmDispatcher(t, twoRouterConfig(srv.URL, "http://127.0.0.1:1"))
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	// The backend just served a different model: a warm load
	// would evict it on a single-slot router, so the pass skips.
	d.warm.noteTraffic("alpha", "other-model", now)
	d.warmTick(now.Add(time.Minute))
	if got := router.loadCalls(); len(got) != 0 {
		t.Fatalf("loads inside the traffic guard = %v, want none", got)
	}
	// After the guard window the assertion goes through.
	d.warmTick(now.Add(warmTrafficGuard + time.Minute))
	if got := router.loadCalls(); len(got) != 1 {
		t.Fatalf("loads after the guard window = %v, want [m1]", got)
	}

	// Traffic in the warm model itself never blocks its own
	// assertion.
	router2 := newFakeRouter(map[string]string{"m1": "unloaded"})
	srv2 := httptest.NewServer(router2.handler())
	defer srv2.Close()
	d2 := warmDispatcher(t, twoRouterConfig(srv2.URL, "http://127.0.0.1:1"))
	d2.warm.noteTraffic("alpha", "m1", now)
	d2.warmTick(now)
	if got := router2.loadCalls(); len(got) != 1 {
		t.Fatalf("loads after same-model traffic = %v, want [m1]", got)
	}
}

func TestWarmGroupedSkip(t *testing.T) {
	router := newFakeRouter(map[string]string{"m1": "unloaded"})
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	agentHits := 0
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agentHits++
		_, _ = w.Write([]byte(`{"noop":true}`))
	}))
	defer agent.Close()
	cfgText := `
backends:
  g1:
    url: ` + srv.URL + `
    dialect: openai
    default_model: m1
    group: gpu
    agent_url: ` + agent.URL + `
    agent_name: one
    warm: [m1]
  g2:
    url: http://127.0.0.1:1
    dialect: openai
    default_model: m2
    group: gpu
    agent_url: ` + agent.URL + `
    agent_name: two
roles:
  brain: m1
default_mode: home
modes:
  home:
    default: g1
server:
  listen: 127.0.0.1:0
  state_file: STATEFILE
`
	d := warmDispatcher(t, cfgText)
	now := time.Now()

	// Residency unknown: warm skips and never calls the agent.
	d.warmTick(now)
	if router.totalHits() != 0 {
		t.Fatalf("non-resident grouped backend received %d hits, want 0", router.totalHits())
	}
	if agentHits != 0 {
		t.Fatalf("warm pass called the group agent %d times, want 0", agentHits)
	}
	// Once g1 is the group's resident, warming proceeds.
	g := d.groups["gpu"]
	g.stateMu.Lock()
	g.resident = "g1"
	g.stateMu.Unlock()
	d.warmTick(now)
	if got := router.loadCalls(); len(got) != 1 {
		t.Fatalf("loads for resident grouped backend = %v, want [m1]", got)
	}
	if agentHits != 0 {
		t.Fatalf("warm pass called the group agent %d times, want 0", agentHits)
	}
}

func TestWarmModelMissingIsConfigProblem(t *testing.T) {
	router := newFakeRouter(map[string]string{"other": "loaded"})
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	cfgText := strings.Replace(twoRouterConfig(srv.URL, "http://127.0.0.1:1"),
		"warm: [m1]", "warm: [ghost]", 1)
	d := warmDispatcher(t, cfgText)

	d.warmTick(time.Now())
	if got := router.loadCalls(); len(got) != 0 {
		t.Fatalf("loads for a missing model = %v, want none", got)
	}
	view := d.warmView()["alpha"]
	if len(view.Models) != 1 || !strings.Contains(view.Models[0].LastError, "not present") {
		t.Fatalf("warm view = %+v, want the missing model error recorded", view)
	}
	// Failure isolation: requests to models that do exist are
	// served normally while the warm entry is broken.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"other","messages":[{"role":"user","content":"x"}]}`))
	rec := httptest.NewRecorder()
	d.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("request beside a broken warm entry: got %d (%s)", rec.Code, rec.Body)
	}
}

func TestWarmUnsupportedNotedHourly(t *testing.T) {
	// An openai backend that answers /health but has no router
	// /models endpoint.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	d := warmDispatcher(t, twoRouterConfig(srv.URL, "http://127.0.0.1:1"))
	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	warmNotes := func() int {
		n := 0
		for _, e := range d.activity.recent(300) {
			if e.Kind == "warm" {
				n++
			}
		}
		return n
	}
	d.warmTick(t0)
	if !d.warmView()["alpha"].Unsupported {
		t.Fatal("backend not marked unsupported after a 404 /models")
	}
	if warmNotes() != 1 {
		t.Fatalf("warm activity notes = %d, want 1 at detection", warmNotes())
	}
	d.warmTick(t0.Add(30 * time.Minute))
	if warmNotes() != 1 {
		t.Fatalf("warm activity notes after 30m = %d, want still 1", warmNotes())
	}
	d.warmTick(t0.Add(61 * time.Minute))
	if warmNotes() != 2 {
		t.Fatalf("warm activity notes after 61m = %d, want 2", warmNotes())
	}
}

func TestWarmLoadReadbackLag(t *testing.T) {
	// Anton's router, observed live: the load returns success
	// while /models still reports the model unloaded for a few
	// seconds. The readback must poll through the lag instead
	// of recording a false failure.
	old := warmReadbackInterval
	warmReadbackInterval = 20 * time.Millisecond
	defer func() { warmReadbackInterval = old }()
	router := newFakeRouter(map[string]string{"m1": "unloaded"})
	router.loadLagReads = 2
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	d := warmDispatcher(t, twoRouterConfig(srv.URL, "http://127.0.0.1:1"))

	d.warmTick(time.Now())
	view := d.warmView()["alpha"]
	if !view.Models[0].Resident {
		t.Fatalf("model not resident after a lagged readback: %+v", view.Models[0])
	}
	if view.Models[0].LastError != "" {
		t.Fatalf("lagged readback recorded an error: %q", view.Models[0].LastError)
	}
}

func TestWarmLoadReadbackFailure(t *testing.T) {
	old := warmReadbackInterval
	warmReadbackInterval = 20 * time.Millisecond
	defer func() { warmReadbackInterval = old }()
	router := newFakeRouter(map[string]string{"m1": "unloaded"})
	router.loadNoop = true // load claims success, model never lands
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	d := warmDispatcher(t, twoRouterConfig(srv.URL, "http://127.0.0.1:1"))

	d.warmTick(time.Now())
	if got := router.loadCalls(); len(got) != 1 {
		t.Fatalf("loads = %v, want [m1]", got)
	}
	view := d.warmView()["alpha"]
	if view.Models[0].Resident {
		t.Fatal("model recorded resident without a confirming readback")
	}
	if !strings.Contains(view.Models[0].LastError, "readback") {
		t.Fatalf("last_error = %q, want a readback failure", view.Models[0].LastError)
	}
}

func TestWarmPassThroughDuringLoad(t *testing.T) {
	router := newFakeRouter(map[string]string{"m1": "unloaded", "other": "loaded"})
	router.loadBlock = make(chan struct{})
	router.loadEntered = make(chan struct{})
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	d := warmDispatcher(t, twoRouterConfig(srv.URL, "http://127.0.0.1:1"))

	done := make(chan struct{})
	go func() {
		d.warmTick(time.Now())
		close(done)
	}()
	select {
	case <-router.loadEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("warm load never started")
	}

	// While the load is blocked mid-flight, a client request
	// naming a model is forwarded byte-identical and answered:
	// warm maintenance never delays the request path.
	sent := `{"model":"other","messages":[{"role":"user","content":"hello"}],"temperature":0}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(sent))
	rec := httptest.NewRecorder()
	d.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("request during warm load: got %d (%s)", rec.Code, rec.Body)
	}
	router.mu.Lock()
	bodies := append([][]byte(nil), router.chatBodies...)
	router.mu.Unlock()
	if len(bodies) != 1 || string(bodies[0]) != sent {
		t.Fatalf("backend received %q, want the client's bytes unchanged %q", bodies, sent)
	}

	close(router.loadBlock)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("warm pass never finished after the load unblocked")
	}
	if view := d.warmView()["alpha"]; !view.Models[0].Resident {
		t.Fatalf("warm view after unblocked load: %+v, want m1 resident", view)
	}
}

func TestWarmExcludedFromActivityAndStats(t *testing.T) {
	router := newFakeRouter(map[string]string{"m1": "unloaded"})
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	d := warmDispatcher(t, twoRouterConfig(srv.URL, "http://127.0.0.1:1"))

	d.warmTick(time.Now())
	d.warmTick(time.Now().Add(time.Minute))
	entries := d.activity.recent(300)
	if len(entries) != 0 {
		t.Fatalf("warm assertions entered the activity ring: %+v", entries)
	}
	summary := throughputSummary(entries)
	if got := summary["by_backend_model"].([]map[string]any); len(got) != 0 {
		t.Fatalf("warm assertions entered throughput stats: %v", got)
	}
}

func TestWarmSettingsEndpoint(t *testing.T) {
	router := newFakeRouter(map[string]string{"m1": "unloaded"})
	srv := httptest.NewServer(router.handler())
	defer srv.Close()
	cfgText := twoRouterConfig(srv.URL, "http://127.0.0.1:1")
	cfgPath := filepath.Join(t.TempDir(), "dispatcher.yaml")
	cfgText = strings.Replace(cfgText, "STATEFILE",
		filepath.Join(t.TempDir(), "mode.json"), 1)
	if err := writeConfigFile(cfgPath, []byte(cfgText)); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(cfg)
	d.cfgPath = cfgPath
	d.warmTick(time.Now())

	req := httptest.NewRequest(http.MethodGet, "/admin/settings", nil)
	rec := httptest.NewRecorder()
	d.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/settings: got %d (%s)", rec.Code, rec.Body)
	}
	var out struct {
		Warm map[string]warmBackendView `json:"warm"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	alpha, ok := out.Warm["alpha"]
	if !ok || len(alpha.Models) != 1 || alpha.Models[0].Model != "m1" || !alpha.Models[0].Resident {
		t.Fatalf("settings warm view = %+v, want alpha/m1 resident", out.Warm)
	}
	if _, ok := out.Warm["beta"]; !ok {
		t.Fatalf("settings warm view missing beta (configured but mode-ignored): %+v", out.Warm)
	}
}
