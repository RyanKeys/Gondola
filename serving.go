package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Serving parameters (SPEC.md section 28): gondola holds the
// desired llama.cpp router parameters for each serving-managed
// backend, renders them into the router's presets file, applies
// them where it has a host channel, stages them where it does not,
// and continuously observes the effective parameters so a mismatch
// surfaces as drift — loudly, in health, the console, and the
// activity feed — instead of as a client's silent failure.
//
// The motivating failure (2026-12-03): a router spawning instances
// with stock settings served coder at n_ctx 4096 while a client
// sent ~24,800-token requests; every request bounced with a
// context-overflow 400 that nothing in gondola could see.

// --- parameter set (section 28.3) ---

// servingParamKinds is the closed parameter set of section 28.3:
// name -> whether the value must be an integer. Config validation
// rejects any other key loudly; growing the set is a schema change.
var servingParamKinds = map[string]bool{ // true = integer value
	"ctx-size":     true,
	"n-cpu-moe":    true,
	"n-gpu-layers": true,
	"parallel":     true,
	"cache-type-k": false,
	"cache-type-v": false,
}

// servingParamNames returns the parameter set in sorted order.
func servingParamNames() []string {
	names := make([]string, 0, len(servingParamKinds))
	for n := range servingParamKinds {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// validateServing checks one backend's serving block (sections
// 28.4 and 28.10). Errors name the backend, the model, and the key.
func validateServing(backend string, b BackendCfg) error {
	s := b.Serving
	if !b.IsOpenAI() {
		return fmt.Errorf("config: backend %q: serving requires the openai dialect (a llama.cpp router); the %q dialect cannot be serving-managed", backend, b.Dialect)
	}
	switch s.Tier {
	case "auto", "manual":
	default:
		return fmt.Errorf("config: backend %q: serving tier %q is not \"auto\" or \"manual\"", backend, s.Tier)
	}
	if s.PresetPath == "" {
		return fmt.Errorf("config: backend %q: serving preset_path is required", backend)
	}
	if s.Tier == "auto" && b.AgentURL == "" {
		return fmt.Errorf("config: backend %q: serving tier \"auto\" requires agent_url (the host channel the preset is written through)", backend)
	}
	if s.ExpectedMinCtx < 0 {
		return fmt.Errorf("config: backend %q: serving expected_min_ctx must not be negative", backend)
	}
	if len(s.Models) == 0 {
		return fmt.Errorf("config: backend %q: serving models is required (at least one router model)", backend)
	}
	for _, model := range sortedServingModels(s.Models) {
		params := s.Models[model]
		if len(params) == 0 {
			return fmt.Errorf("config: backend %q: serving model %q: at least one parameter is required", backend, model)
		}
		for _, key := range sortedParamKeys(params) {
			isInt, known := servingParamKinds[key]
			if !known {
				return fmt.Errorf("config: backend %q: serving model %q: unknown parameter %q (section 28.3 allows: %s)", backend, model, key, strings.Join(servingParamNames(), ", "))
			}
			v := params[key]
			if isInt {
				n, ok := v.Int()
				if !ok {
					return fmt.Errorf("config: backend %q: serving model %q: parameter %q must be an integer, got %q", backend, model, key, string(v))
				}
				if key == "ctx-size" && n < 1024 {
					return fmt.Errorf("config: backend %q: serving model %q: ctx-size %d is below the 1024 floor (section 28.10)", backend, model, n)
				}
			} else if string(v) == "" {
				return fmt.Errorf("config: backend %q: serving model %q: parameter %q must not be empty", backend, model, key)
			}
		}
	}
	return nil
}

func sortedServingModels(m map[string]map[string]ServingParam) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func sortedParamKeys(m map[string]ServingParam) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// desiredParams returns one model's desired parameters as plain
// strings, the form rendering, drift, and spawn arguments all
// compare in.
func (s *ServingCfg) desiredParams(model string) map[string]string {
	out := map[string]string{}
	for k, v := range s.Models[model] {
		out[k] = string(v)
	}
	return out
}

// desiredSnapshot deep-copies the whole desired map.
func (s *ServingCfg) desiredSnapshot() map[string]map[string]string {
	out := make(map[string]map[string]string, len(s.Models))
	for _, model := range sortedServingModels(s.Models) {
		out[model] = s.desiredParams(model)
	}
	return out
}

// --- preset rendering (section 28.5) ---

// renderServingPreset renders a backend's complete presets.ini
// from its serving block: the whole file, single source of truth,
// deterministic (models and keys sorted) so diffs are reviewable.
// Sections carry parameters only; the router matches them to the
// models it discovers by name.
func renderServingPreset(s *ServingCfg) string {
	return renderPresetFromDesired(s.desiredSnapshot())
}

func renderPresetFromDesired(desired map[string]map[string]string) string {
	models := make([]string, 0, len(desired))
	for m := range desired {
		models = append(models, m)
	}
	sort.Strings(models)
	var b strings.Builder
	for _, model := range models {
		fmt.Fprintf(&b, "[%s]\n", model)
		keys := make([]string, 0, len(desired[model]))
		for k := range desired[model] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s = %s\n", k, desired[model][k])
		}
	}
	return b.String()
}

// servingLaunchLine renders the router launch line a manual-tier
// operator relaunches with (section 28.5): the models directory is
// the preset file's own directory, as on both fleet machines.
func servingLaunchLine(b BackendCfg) string {
	s := b.Serving
	dir, sep := servingDirOf(s.PresetPath)
	port := ""
	if u, err := url.Parse(b.URL); err == nil {
		port = u.Port()
	}
	if port == "" {
		port = "8080"
	}
	bin := "llama serve"
	if sep == "/" {
		bin = "llama-server"
	}
	return fmt.Sprintf("%s --host 0.0.0.0 --port %s --models-dir %s --models-preset %s",
		bin, port, dir, s.PresetPath)
}

// servingDirOf splits a host path into directory and separator,
// Windows or POSIX.
func servingDirOf(path string) (string, string) {
	if i := strings.LastIndex(path, `\`); i >= 0 {
		return path[:i], `\`
	}
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[:i], "/"
	}
	return ".", "/"
}

// --- router client ---

// routerModel is one entry of a llama.cpp router's model list,
// reduced to what serving observes (section 28.7).
type routerModel struct {
	ID       string
	Loaded   bool
	Args     []string
	TrainCtx int
}

// routerClient talks to one backend's llama.cpp router. Probes use
// short explicit timeouts; only the proxy path is unbounded
// (DESIGN.md invariant 2).
type routerClient struct {
	base   string
	apiKey string
	http   *http.Client
}

func newRouterClient(b BackendCfg) routerClient {
	return routerClient{
		base:   strings.TrimRight(b.URL, "/"),
		apiKey: b.APIKey,
		http:   &http.Client{Timeout: 10 * time.Second},
	}
}

// routerErrHas reports whether a router call's error carries
// one of the router's own phrases — the router API is
// stringly-typed here ("model is not running", "model is
// already running"), and the apply flow treats those two as
// states, not failures.
func routerErrHas(err error, subs ...string) bool {
	if err == nil {
		return false
	}
	for _, s := range subs {
		if strings.Contains(err.Error(), s) {
			return true
		}
	}
	return false
}

func (c routerClient) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("router GET %s: %s: %s", path, resp.Status, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func (c routerClient) post(ctx context.Context, path string, payload any) error {
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("router POST %s: %s: %s", path, resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

// models lists the router's models. The router serves the same
// shape at /models and /v1/models; /models is canonical, the
// fallback covers builds that only expose the OpenAI surface.
func (c routerClient) models(ctx context.Context) ([]routerModel, error) {
	raw, err := c.get(ctx, "/models")
	if err != nil {
		raw, err = c.get(ctx, "/v1/models")
		if err != nil {
			return nil, err
		}
	}
	return parseRouterModels(raw)
}

func parseRouterModels(raw []byte) ([]routerModel, error) {
	var list struct {
		Data []struct {
			ID     string `json:"id"`
			Status struct {
				Value string   `json:"value"`
				Args  []string `json:"args"`
			} `json:"status"`
			ContextLength int `json:"context_length"`
			Meta          struct {
				NCtxTrain int `json:"n_ctx_train"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("router model list: %w", err)
	}
	out := make([]routerModel, 0, len(list.Data))
	for _, m := range list.Data {
		train := m.ContextLength
		if train == 0 {
			train = m.Meta.NCtxTrain
		}
		out = append(out, routerModel{
			ID:       m.ID,
			Loaded:   m.Status.Value == "loaded",
			Args:     m.Status.Args,
			TrainCtx: train,
		})
	}
	return out, nil
}

// reload asks the router to re-read its presets file.
func (c routerClient) reload(ctx context.Context) error {
	_, err := c.get(ctx, "/models?reload=1")
	return err
}

func (c routerClient) unload(ctx context.Context, model string) error {
	return c.post(ctx, "/models/unload", map[string]string{"model": model})
}

func (c routerClient) load(ctx context.Context, model string) error {
	return c.post(ctx, "/models/load", map[string]string{"model": model})
}

// --- spawn arguments and overflow errors (section 28.7) ---

// spawnArgAliases maps the spellings a router puts on a child's
// command line onto the canonical section 28.3 parameter names.
var spawnArgAliases = map[string]string{
	"ctx-size":     "ctx-size",
	"c":            "ctx-size",
	"n-cpu-moe":    "n-cpu-moe",
	"cache-type-k": "cache-type-k",
	"cache-type-v": "cache-type-v",
	"n-gpu-layers": "n-gpu-layers",
	"gpu-layers":   "n-gpu-layers",
	"ngl":          "n-gpu-layers",
	"parallel":     "parallel",
	"np":           "parallel",
}

// parseSpawnArgs reduces a spawned instance's argument vector to
// the observed serving parameters, in canonical names. Arguments
// outside the section 28.3 set are ignored: serving observes what
// it manages.
func parseSpawnArgs(args []string) map[string]string {
	out := map[string]string{}
	for i := 0; i < len(args); i++ {
		tok := args[i]
		name, val, hasVal := strings.Cut(tok, "=")
		name = strings.TrimLeft(name, "-")
		canon, ok := spawnArgAliases[name]
		if !ok {
			continue
		}
		if !hasVal {
			if i+1 >= len(args) {
				continue
			}
			i++
			val = args[i]
		}
		out[canon] = val
	}
	return out
}

var exceedCtxTextRe = regexp.MustCompile(`available context size \((\d+) tokens\)`)

// parseExceedCtx extracts the serving context size from a
// llama.cpp context-overflow error body. The JSON form carries
// error.n_ctx; the message text ("request (24807 tokens) exceeds
// the available context size (4096 tokens)") is the fallback. The
// body may be a single response or the tail of a stream, so JSON
// objects are scanned newest-first, as in section 20.
func parseExceedCtx(body []byte) (int, bool) {
	for _, obj := range lastJSONLines(body) {
		var e struct {
			Error struct {
				NCtx int `json:"n_ctx"`
			} `json:"error"`
		}
		if err := json.Unmarshal(obj, &e); err == nil && e.Error.NCtx > 0 {
			return e.Error.NCtx, true
		}
	}
	if m := exceedCtxTextRe.FindSubmatch(body); m != nil {
		if n, err := strconv.Atoi(string(m[1])); err == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

// --- drift (sections 28.2, 28.7, 28.10) ---

// computeModelDrift compares one model's observed parameters with
// its desired ones. An unloaded model asserts no drift: there is
// no observed state to disagree with (the overflow path in the
// proxy is what catches a bad spawn the moment it serves). The
// train-cap rule (section 28.10): llama.cpp caps ctx-size at the
// model's train context silently, so both sides of the ctx
// comparison are capped at the train context when the router
// reports one — a spawn arg of 65536 on a 40960-train model
// serves at 40960, which is exactly what a 65536 desire means.
func computeModelDrift(desired, observed map[string]string, loaded bool, trainCtx, expectedMinCtx int) (bool, []string) {
	if !loaded {
		return false, nil
	}
	var details []string
	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		want := desired[k]
		got, present := observed[k]
		switch {
		case !present:
			details = append(details, fmt.Sprintf("%s not in spawn args (want %s)", k, want))
		case k == "ctx-size" && trainCtx > 0:
			wn, wok := ServingParam(want).Int()
			gn, gok := ServingParam(got).Int()
			if wok && gok {
				if wn > trainCtx {
					wn = trainCtx
				}
				if gn > trainCtx {
					gn = trainCtx
				}
				if wn != gn {
					details = append(details, fmt.Sprintf("%s: observed %s, want %s (train cap %d)", k, got, want, trainCtx))
				}
			} else if got != want {
				details = append(details, fmt.Sprintf("%s: observed %s, want %s", k, got, want))
			}
		case got != want:
			details = append(details, fmt.Sprintf("%s: observed %s, want %s", k, got, want))
		}
	}
	if expectedMinCtx > 0 {
		if raw, present := observed["ctx-size"]; present {
			if n, ok := ServingParam(raw).Int(); ok && n < expectedMinCtx {
				details = append(details, fmt.Sprintf("ctx-size %d below expected_min_ctx %d", n, expectedMinCtx))
			}
		}
	}
	return len(details) > 0, details
}

// changedParams lists the parameters whose value differs between
// two desired snapshots of one model, as "key old->new" strings
// (a missing side renders as "-").
func changedParams(old, new map[string]string) []string {
	keys := map[string]bool{}
	for k := range old {
		keys[k] = true
	}
	for k := range new {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	var out []string
	for _, k := range sorted {
		ov, ook := old[k]
		nv, nok := new[k]
		if ook && nok && ov == nv {
			continue
		}
		if !ook {
			ov = "-"
		}
		if !nok {
			nv = "-"
		}
		out = append(out, fmt.Sprintf("%s %s->%s", k, ov, nv))
	}
	return out
}

// --- runtime state ---

// servingModelState is the observed state of one router model.
type servingModelState struct {
	Loaded        bool              `json:"loaded"`
	Observed      map[string]string `json:"observed,omitempty"`
	TrainCtx      int               `json:"train_ctx,omitempty"`
	ObservedCtx   int               `json:"observed_ctx,omitempty"`
	Drift         bool              `json:"drift"`
	DriftDetails  []string          `json:"drift_details,omitempty"`
	PendingVerify bool              `json:"pending_verify,omitempty"`
	// The passive overflow signal (28.7): the n_ctx parsed from
	// the model's most recent context-overflow 400, and the
	// spawn-arg ctx it was recorded against. It outranks the
	// spawn args for drift until the model respawns with
	// different args — an overflow is ground truth about what
	// actually served, whatever the args claim.
	LastOverflowCtx    int    `json:"last_overflow_ctx,omitempty"`
	LastOverflowAt     string `json:"last_overflow_at,omitempty"`
	overflowAgainstCtx int
}

// servingBackendState is one backend's serving runtime state:
// the desired snapshots applies rotate through, the preset
// contents rollback restores, and the observed model states.
// In-memory by design, like the activity log: a restart
// re-adopts the config as desired and the startup render as the
// believed-on-host preset.
type servingBackendState struct {
	mu             sync.Mutex
	appliedDesired map[string]map[string]string // desired as of the last apply (or startup)
	prevDesired    map[string]map[string]string // desired before the last apply; revert's target
	override       map[string]map[string]string // revert's desired override; nil = use config
	lastApplied    string                       // preset content believed on the host
	prevApplied    string                       // preset content before the last apply
	lastChanged    []string                     // models the last apply changed
	staged         bool                         // manual tier: desired staged, awaiting observation
	stagedDesired  map[string]map[string]string
	verified       bool // manual tier: staged values observed live
	models         map[string]*servingModelState
	lastPoll       time.Time
	pollErr        string
	rollingBack    bool
}

// servingTracker holds every serving-managed backend's state and
// the per-model in-flight counts applies drain on (the section 26
// counter is per-backend; an apply waits on its own model only).
type servingTracker struct {
	mu       sync.Mutex
	backends map[string]*servingBackendState
	inflight map[string]int
}

func newServingTracker(cfg *Config) *servingTracker {
	t := &servingTracker{
		backends: map[string]*servingBackendState{},
		inflight: map[string]int{},
	}
	for _, name := range cfg.BackendNames() {
		b := cfg.Backends[name]
		if b.Serving == nil {
			continue
		}
		t.backends[name] = &servingBackendState{
			appliedDesired: b.Serving.desiredSnapshot(),
			lastApplied:    renderServingPreset(b.Serving),
			models:         map[string]*servingModelState{},
		}
	}
	return t
}

func (t *servingTracker) state(backend string) *servingBackendState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.backends[backend]
}

func modelKey(backend, model string) string { return backend + "\x00" + model }

func (t *servingTracker) incModel(backend, model string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inflight[modelKey(backend, model)]++
}

func (t *servingTracker) decModel(backend, model string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := modelKey(backend, model)
	if t.inflight[k] > 0 {
		t.inflight[k]--
	}
}

func (t *servingTracker) modelInflight(backend, model string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inflight[modelKey(backend, model)]
}

// effectiveDesired returns the backend's desired snapshot: the
// revert override when one is active, else the config's.
func (d *Dispatcher) effectiveDesired(backend string) map[string]map[string]string {
	st := d.serving.state(backend)
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.override != nil {
		return cloneDesired(st.override)
	}
	return d.cfg.Backends[backend].Serving.desiredSnapshot()
}

func cloneDesired(in map[string]map[string]string) map[string]map[string]string {
	out := make(map[string]map[string]string, len(in))
	for m, params := range in {
		cp := make(map[string]string, len(params))
		for k, v := range params {
			cp[k] = v
		}
		out[m] = cp
	}
	return out
}

// servingEvent records a SERVING-* line in the stdout log and the
// activity feed (section 28.7). The log line is the canonical
// text; the activity entry carries the same text in its detail.
func (d *Dispatcher) servingEvent(backend, model, line string) {
	d.logf("%s", line)
	d.activity.add(activityEntry{Kind: "serving", Backend: backend, Served: model, Detail: line})
}

// refreshServing polls one serving-managed backend's router and
// folds the result into its state: observed parameters, drift
// (with a SERVING-DRIFT line on state change only), deferred
// apply verifications, and manual-tier staged verification.
// Polls are cached for five seconds unless forced — the health
// cadence in this codebase is the console's own polling, and
// /health and /admin/serving both read through here.
func (d *Dispatcher) refreshServing(backend string, force bool) {
	bcfg, ok := d.cfg.Backends[backend]
	if !ok || bcfg.Serving == nil {
		return
	}
	st := d.serving.state(backend)
	if st == nil {
		return
	}
	st.mu.Lock()
	if !force && time.Since(st.lastPoll) < 5*time.Second {
		st.mu.Unlock()
		return
	}
	st.lastPoll = time.Now()
	st.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	models, err := newRouterClient(bcfg).models(ctx)
	cancel()
	if err != nil {
		st.mu.Lock()
		st.pollErr = err.Error()
		st.mu.Unlock()
		return
	}

	desired := d.effectiveDesired(backend)
	type driftEvent struct{ model, line string }
	var events []string
	var verifyFailModel, verifyFailDetail string

	st.mu.Lock()
	st.pollErr = ""
	for _, rm := range models {
		ms := st.models[rm.ID]
		if ms == nil {
			ms = &servingModelState{}
			st.models[rm.ID] = ms
		}
		ms.Loaded = rm.Loaded
		if rm.TrainCtx > 0 {
			ms.TrainCtx = rm.TrainCtx
		}
		if rm.Loaded {
			ms.Observed = parseSpawnArgs(rm.Args)
			if raw, present := ms.Observed["ctx-size"]; present {
				if n, ok := ServingParam(raw).Int(); ok {
					ms.ObservedCtx = n
				}
			}
		}
		// The passive overflow signal is ground truth about
		// what actually served: it fills in when the spawn
		// args do not carry ctx-size, and it outranks the
		// args while they still say what they said when the
		// overflow was recorded. A respawn with different
		// args retires it.
		observed := ms.Observed
		if ms.Loaded && ms.LastOverflowCtx > 0 {
			argsCtx, argsPresent := 0, false
			if raw, present := observed["ctx-size"]; present {
				if n, ok := ServingParam(raw).Int(); ok {
					argsCtx, argsPresent = n, true
				}
			}
			switch {
			case !argsPresent:
				observed = cloneStringMap(observed)
				observed["ctx-size"] = strconv.Itoa(ms.LastOverflowCtx)
				ms.ObservedCtx = ms.LastOverflowCtx
			case argsCtx == ms.overflowAgainstCtx && ms.LastOverflowCtx != argsCtx:
				observed = cloneStringMap(observed)
				observed["ctx-size"] = strconv.Itoa(ms.LastOverflowCtx)
				ms.ObservedCtx = ms.LastOverflowCtx
			case argsCtx != ms.overflowAgainstCtx:
				ms.LastOverflowCtx = 0
				ms.LastOverflowAt = ""
				ms.overflowAgainstCtx = 0
			}
		}
		want := desired[rm.ID]
		drift, details := computeModelDrift(want, observed, rm.Loaded, ms.TrainCtx, bcfg.Serving.ExpectedMinCtx)
		if drift != ms.Drift {
			verb := "drift"
			if !drift {
				verb = "resolved"
			}
			line := fmt.Sprintf("SERVING-DRIFT backend=%s model=%s %s", backend, rm.ID, verb)
			if drift {
				line += ": " + strings.Join(details, "; ")
			}
			events = append(events, line)
			_ = driftEvent{}
		}
		ms.Drift = drift
		ms.DriftDetails = details
		if ms.PendingVerify && rm.Loaded {
			ms.PendingVerify = false
			if drift {
				events = append(events, fmt.Sprintf("SERVING-VERIFY backend=%s model=%s FAIL: %s", backend, rm.ID, strings.Join(details, "; ")))
				verifyFailModel = rm.ID
				verifyFailDetail = strings.Join(details, "; ")
			} else {
				events = append(events, fmt.Sprintf("SERVING-VERIFY backend=%s model=%s pass", backend, rm.ID))
			}
		}
	}
	// Manual tier: staged values observed live on every desired
	// model flips staged -> verified (section 28.6).
	if st.staged && !st.verified {
		all := len(st.stagedDesired) > 0
		for model, want := range st.stagedDesired {
			ms := st.models[model]
			if ms == nil || !ms.Loaded {
				all = false
				break
			}
			if drift, _ := computeModelDrift(want, ms.Observed, true, ms.TrainCtx, bcfg.Serving.ExpectedMinCtx); drift {
				all = false
				break
			}
		}
		if all {
			st.verified = true
			st.staged = false
			events = append(events, fmt.Sprintf("SERVING-VERIFY backend=%s staged parameters observed live; manual apply verified", backend))
		}
	}
	needRollback := verifyFailModel != "" && bcfg.Serving.Tier == "auto" && !st.rollingBack
	if needRollback {
		st.rollingBack = true
	}
	st.mu.Unlock()

	for _, line := range events {
		model := ""
		if i := strings.Index(line, "model="); i >= 0 {
			rest := line[i+len("model="):]
			if j := strings.IndexByte(rest, ' '); j >= 0 {
				model = rest[:j]
			} else {
				model = rest
			}
		}
		d.servingEvent(backend, model, line)
	}
	if needRollback {
		cause := fmt.Sprintf("deferred verification failed for model %s: %s", verifyFailModel, verifyFailDetail)
		if err := d.rollbackServing(backend, cause); err != nil {
			d.servingEvent(backend, verifyFailModel, fmt.Sprintf("SERVING-APPLY-FAIL backend=%s rollback failed: %v", backend, err))
		}
		st.mu.Lock()
		st.rollingBack = false
		st.mu.Unlock()
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// recordServingCtx folds a context-overflow signal from the proxy
// (section 28.7) into the backend's state: the serving context of
// the model that just bounced a request is now known, whatever
// its spawn args said.
func (d *Dispatcher) recordServingCtx(backend, model string, nCtx int) {
	st := d.serving.state(backend)
	if st == nil {
		return
	}
	bcfg := d.cfg.Backends[backend]
	desired := d.effectiveDesired(backend)
	st.mu.Lock()
	ms := st.models[model]
	if ms == nil {
		ms = &servingModelState{}
		st.models[model] = ms
	}
	changed := ms.LastOverflowCtx != nCtx
	ms.LastOverflowCtx = nCtx
	ms.LastOverflowAt = time.Now().Format(time.RFC3339)
	ms.overflowAgainstCtx = ms.ObservedCtx
	ms.ObservedCtx = nCtx
	observed := cloneStringMap(ms.Observed)
	observed["ctx-size"] = strconv.Itoa(nCtx)
	drift, details := computeModelDrift(desired[model], observed, true, ms.TrainCtx, bcfg.Serving.ExpectedMinCtx)
	driftChanged := drift != ms.Drift
	ms.Drift = drift
	ms.DriftDetails = details
	st.mu.Unlock()
	if changed {
		d.logf("SERVING-CTX backend=%s model=%s observed n_ctx=%d (from context-overflow response)", backend, model, nCtx)
	}
	if driftChanged && drift {
		d.servingEvent(backend, model, fmt.Sprintf("SERVING-DRIFT backend=%s model=%s drift: %s", backend, model, strings.Join(details, "; ")))
	}
}

// --- apply (section 28.6) and rollback (section 28.8) ---

type servingApplyResult struct {
	Backend    string              `json:"backend"`
	Tier       string              `json:"tier"`
	Changed    []string            `json:"changed_models"`
	Changes    map[string][]string `json:"changes,omitempty"`
	Staged     bool                `json:"staged,omitempty"`
	Verified   []string            `json:"verified_models,omitempty"`
	Preset     string              `json:"preset,omitempty"`
	LaunchLine string              `json:"launch_line,omitempty"`
	Note       string              `json:"note,omitempty"`
}

// writePresetViaAgent writes the rendered preset through the
// backend's §25 agent channel: POST /preset on the agent, token
// auth, the request body written to the configured preset path
// and nothing else (section 28.11).
func (d *Dispatcher) writePresetViaAgent(b BackendCfg, content string) error {
	req, err := http.NewRequest(http.MethodPost,
		strings.TrimRight(b.AgentURL, "/")+"/preset", strings.NewReader(content))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain")
	if b.AgentToken != "" {
		req.Header.Set("Authorization", "Bearer "+b.AgentToken)
	}
	resp, err := agentClient.Do(req)
	if err != nil {
		return fmt.Errorf("agent preset write: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("agent preset write: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

// readPresetViaAgent reads the preset file currently on the
// host through the same channel (GET /preset). An apply captures
// it before overwriting, so rollback restores the bytes that
// were actually serving — not a render gondola merely believes
// was there (section 28.8). Agents without the read endpoint
// fail here and the caller falls back to the tracked content.
func (d *Dispatcher) readPresetViaAgent(b BackendCfg) (string, error) {
	req, err := http.NewRequest(http.MethodGet,
		strings.TrimRight(b.AgentURL, "/")+"/preset", nil)
	if err != nil {
		return "", err
	}
	if b.AgentToken != "" {
		req.Header.Set("Authorization", "Bearer "+b.AgentToken)
	}
	resp, err := agentClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("agent preset read: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("agent preset read: %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// waitModelIdle polls until the model has no in-flight proxied
// requests, or the timeout lapses.
func (d *Dispatcher) waitModelIdle(backend, model string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if d.serving.modelInflight(backend, model) == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// waitModelLoaded polls the router until the model reports loaded.
func (d *Dispatcher) waitModelLoaded(b BackendCfg, model string, timeout time.Duration) (routerModel, error) {
	client := newRouterClient(b)
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		models, err := client.models(ctx)
		cancel()
		if err == nil {
			for _, rm := range models {
				if rm.ID == model && rm.Loaded {
					return rm, nil
				}
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return routerModel{}, fmt.Errorf("model %s did not report loaded within %s (last poll: %v)", model, timeout, lastErr)
			}
			return routerModel{}, fmt.Errorf("model %s did not report loaded within %s", model, timeout)
		}
		time.Sleep(time.Second)
	}
}

// applyServing runs the section 28.6 apply for one backend.
func (d *Dispatcher) applyServing(backend string, loadNow bool) (*servingApplyResult, error) {
	bcfg, ok := d.cfg.Backends[backend]
	if !ok {
		return nil, fmt.Errorf("unknown backend %q", backend)
	}
	if bcfg.Serving == nil {
		return nil, fmt.Errorf("backend %q has no serving block; nothing to apply", backend)
	}
	st := d.serving.state(backend)
	desired := d.effectiveDesired(backend)
	res := &servingApplyResult{Backend: backend, Tier: bcfg.Serving.Tier, Changed: []string{}, Changes: map[string][]string{}}

	if bcfg.Serving.Tier == "manual" {
		st.mu.Lock()
		st.staged = true
		st.verified = false
		st.stagedDesired = cloneDesired(desired)
		st.mu.Unlock()
		res.Staged = true
		res.Preset = renderPresetFromDesired(desired)
		res.LaunchLine = servingLaunchLine(bcfg)
		d.servingEvent(backend, "", fmt.Sprintf("SERVING-APPLY backend=%s tier=manual staged (operator relaunch applies)", backend))
		return res, nil
	}

	// Auto tier. A model counts as changed when the desired
	// differs from the last applied snapshot, OR when the model
	// is loaded with arguments that disagree with the desired —
	// the second signal is the one that matters after a config
	// edit and restart, when the snapshot re-initialises from
	// the new config but the host still serves the old values.
	d.refreshServing(backend, true)
	content := renderPresetFromDesired(desired)
	st.mu.Lock()
	applied := cloneDesired(st.appliedDesired)
	drifted := map[string][]string{}
	for m, ms := range st.models {
		if ms.Loaded && ms.Drift {
			drifted[m] = ms.DriftDetails
		}
	}
	st.mu.Unlock()
	var changed []string
	modelSet := map[string]bool{}
	for m := range applied {
		modelSet[m] = true
	}
	for m := range desired {
		modelSet[m] = true
	}
	for m := range drifted {
		modelSet[m] = true
	}
	for m := range modelSet {
		ch := changedParams(applied[m], desired[m])
		if len(ch) == 0 {
			if det, isDrifted := drifted[m]; isDrifted {
				ch = []string{"observed drift: " + strings.Join(det, "; ")}
			}
		}
		if len(ch) > 0 {
			changed = append(changed, m)
			res.Changes[m] = ch
		}
	}
	sort.Strings(changed)
	res.Changed = changed

	// Capture the preset actually on the host before
	// overwriting it: rollback restores real bytes (28.8). An
	// agent without the read endpoint — or an empty read —
	// falls back to the content gondola last applied itself.
	prevContent, rerr := d.readPresetViaAgent(bcfg)
	st.mu.Lock()
	if rerr != nil || strings.TrimSpace(prevContent) == "" {
		prevContent = st.lastApplied
	}
	st.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := newRouterClient(bcfg)
	// Drain every changed model first, then unload, and only
	// then write + reload. The order is dictated by the router
	// build in the fleet (drill evidence, 2026-12-03): a preset
	// reload drops loaded models from the router's registry —
	// an unload attempted after a reload fails with "model is
	// not running" while the instance still holds its memory —
	// so the unload must happen while the registry still knows
	// the instance, and the reload only once nothing is running
	// on the old parameters. A drain timeout therefore aborts
	// with the host completely untouched: nothing written,
	// nothing unloaded (section 28.6, order as amended).
	for _, model := range changed {
		if !d.waitModelIdle(backend, model, 120*time.Second) {
			return nil, fmt.Errorf("apply aborted: model %s on backend %s still has in-flight requests after 120s; nothing written or unloaded", model, backend)
		}
	}
	for _, model := range changed {
		if err := client.unload(ctx, model); err != nil && !routerErrHas(err, "is not running", "is not found") {
			return nil, fmt.Errorf("router unload of %s: %w", model, err)
		}
	}
	if err := d.writePresetViaAgent(bcfg, content); err != nil {
		return nil, err
	}
	if err := client.reload(ctx); err != nil {
		return nil, fmt.Errorf("router reload after preset write: %w", err)
	}
	st.mu.Lock()
	st.prevDesired = applied
	st.appliedDesired = cloneDesired(desired)
	st.prevApplied = prevContent
	st.lastApplied = content
	st.lastChanged = changed
	for _, model := range changed {
		ms := st.models[model]
		if ms == nil {
			ms = &servingModelState{}
			st.models[model] = ms
		}
		ms.PendingVerify = !loadNow
	}
	st.mu.Unlock()

	var changeText []string
	for _, model := range changed {
		changeText = append(changeText, fmt.Sprintf("%s: %s", model, strings.Join(res.Changes[model], ", ")))
	}
	d.servingEvent(backend, "", fmt.Sprintf("SERVING-APPLY backend=%s tier=auto changed=[%s]", backend, strings.Join(changeText, "; ")))

	if loadNow {
		for _, model := range changed {
			// "already running" is a load already in flight
			// (an operator request may have raced the apply);
			// the wait below is the real success test.
			if err := client.load(ctx, model); err != nil && !routerErrHas(err, "already running") {
				d.rollbackServingQuiet(backend, fmt.Sprintf("router load of %s failed: %v", model, err))
				return nil, fmt.Errorf("apply failed loading model %s: %w (previous preset restored)", model, err)
			}
			rm, err := d.waitModelLoaded(bcfg, model, 180*time.Second)
			if err != nil {
				d.rollbackServingQuiet(backend, err.Error())
				return nil, fmt.Errorf("apply failed: %w (previous preset restored)", err)
			}
			observed := parseSpawnArgs(rm.Args)
			drift, details := computeModelDrift(desired[model], observed, true, rm.TrainCtx, bcfg.Serving.ExpectedMinCtx)
			if drift {
				cause := fmt.Sprintf("model %s loaded with parameters that do not match desired: %s", model, strings.Join(details, "; "))
				d.rollbackServingQuiet(backend, cause)
				return nil, fmt.Errorf("apply verification failed: %s (previous preset restored)", cause)
			}
			st.mu.Lock()
			if ms := st.models[model]; ms != nil {
				ms.PendingVerify = false
				ms.Loaded = true
				ms.Observed = observed
				ms.Drift = false
				ms.DriftDetails = nil
			}
			st.mu.Unlock()
			res.Verified = append(res.Verified, model)
			d.servingEvent(backend, model, fmt.Sprintf("SERVING-VERIFY backend=%s model=%s pass", backend, model))
		}
	}
	d.refreshServing(backend, true)
	return res, nil
}

// rollbackServing restores the previous preset and reloads the
// models the last apply changed, on the old parameters (section
// 28.8). The failure is logged as SERVING-APPLY-FAIL with the
// cause verbatim before the restore is attempted.
func (d *Dispatcher) rollbackServing(backend, cause string) error {
	d.servingEvent(backend, "", fmt.Sprintf("SERVING-APPLY-FAIL backend=%s %s", backend, cause))
	return d.rollbackRestore(backend)
}

func (d *Dispatcher) rollbackServingQuiet(backend, cause string) {
	if err := d.rollbackServing(backend, cause); err != nil {
		d.servingEvent(backend, "", fmt.Sprintf("SERVING-APPLY-FAIL backend=%s rollback itself failed: %v", backend, err))
	}
}

func (d *Dispatcher) rollbackRestore(backend string) error {
	bcfg := d.cfg.Backends[backend]
	st := d.serving.state(backend)
	st.mu.Lock()
	content := st.prevApplied
	changed := append([]string(nil), st.lastChanged...)
	prevDesired := cloneDesired(st.prevDesired)
	st.mu.Unlock()
	if content == "" {
		return fmt.Errorf("no previous preset retained for backend %s", backend)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := newRouterClient(bcfg)
	// Same ordering rule as apply: unload before the reload,
	// while the registry still knows any running instance.
	for _, model := range changed {
		_ = client.unload(ctx, model)
	}
	if err := d.writePresetViaAgent(bcfg, content); err != nil {
		return err
	}
	if err := client.reload(ctx); err != nil {
		return fmt.Errorf("router reload during rollback: %w", err)
	}
	for _, model := range changed {
		if err := client.load(ctx, model); err != nil && !routerErrHas(err, "already running") {
			return fmt.Errorf("rollback load of %s: %w", model, err)
		}
		if _, err := d.waitModelLoaded(bcfg, model, 180*time.Second); err != nil {
			return fmt.Errorf("rollback: %w", err)
		}
	}
	st.mu.Lock()
	st.lastApplied = content
	st.prevApplied = ""
	if prevDesired != nil {
		st.appliedDesired = prevDesired
	}
	st.prevDesired = nil
	st.lastChanged = nil
	for _, model := range changed {
		if ms := st.models[model]; ms != nil {
			ms.PendingVerify = false
		}
	}
	st.mu.Unlock()
	d.refreshServing(backend, true)
	return nil
}

// revertServing restores the desired state from before the last
// apply (section 28.8): it becomes the effective desired via the
// revert override, and is then applied (auto) or staged (manual)
// like any other apply.
func (d *Dispatcher) revertServing(backend string) (*servingApplyResult, error) {
	bcfg, ok := d.cfg.Backends[backend]
	if !ok {
		return nil, fmt.Errorf("unknown backend %q", backend)
	}
	if bcfg.Serving == nil {
		return nil, fmt.Errorf("backend %q has no serving block; nothing to revert", backend)
	}
	st := d.serving.state(backend)
	st.mu.Lock()
	if st.prevDesired == nil {
		st.mu.Unlock()
		return nil, fmt.Errorf("backend %q: no previous desired state retained (revert is available after an apply)", backend)
	}
	st.override = cloneDesired(st.prevDesired)
	st.mu.Unlock()
	d.servingEvent(backend, "", fmt.Sprintf("SERVING-REVERT backend=%s desired restored to the pre-apply state", backend))
	return d.applyServing(backend, true)
}

// --- API surface (section 28.9) ---

type servingModelView struct {
	Model           string            `json:"model"`
	Desired         map[string]string `json:"desired"`
	Observed        map[string]string `json:"observed,omitempty"`
	Loaded          bool              `json:"loaded"`
	TrainCtx        int               `json:"train_ctx,omitempty"`
	ObservedCtx     int               `json:"observed_ctx,omitempty"`
	Drift           bool              `json:"drift"`
	DriftDetails    []string          `json:"drift_details,omitempty"`
	PendingVerify   bool              `json:"pending_verify,omitempty"`
	LastOverflowCtx int               `json:"last_overflow_ctx,omitempty"`
	LastOverflowAt  string            `json:"last_overflow_at,omitempty"`
}

type servingBackendView struct {
	Backend        string             `json:"backend"`
	Tier           string             `json:"tier"`
	PresetPath     string             `json:"preset_path"`
	ExpectedMinCtx int                `json:"expected_min_ctx,omitempty"`
	Drift          bool               `json:"drift"`
	Staged         bool               `json:"staged,omitempty"`
	Verified       bool               `json:"verified,omitempty"`
	OverrideActive bool               `json:"override_active,omitempty"`
	LaunchLine     string             `json:"launch_line,omitempty"`
	PollError      string             `json:"poll_error,omitempty"`
	Models         []servingModelView `json:"models"`
}

func (d *Dispatcher) servingView(backend string) servingBackendView {
	bcfg := d.cfg.Backends[backend]
	st := d.serving.state(backend)
	desired := d.effectiveDesired(backend)
	view := servingBackendView{
		Backend:        backend,
		Tier:           bcfg.Serving.Tier,
		PresetPath:     bcfg.Serving.PresetPath,
		ExpectedMinCtx: bcfg.Serving.ExpectedMinCtx,
		Models:         []servingModelView{},
	}
	if bcfg.Serving.Tier == "manual" {
		view.LaunchLine = servingLaunchLine(bcfg)
	}
	st.mu.Lock()
	view.Staged = st.staged
	view.Verified = st.verified
	view.OverrideActive = st.override != nil
	view.PollError = st.pollErr
	modelNames := map[string]bool{}
	for m := range desired {
		modelNames[m] = true
	}
	for m := range st.models {
		modelNames[m] = true
	}
	names := make([]string, 0, len(modelNames))
	for m := range modelNames {
		names = append(names, m)
	}
	sort.Strings(names)
	for _, m := range names {
		mv := servingModelView{Model: m, Desired: desired[m]}
		if ms := st.models[m]; ms != nil {
			mv.Loaded = ms.Loaded
			mv.Observed = ms.Observed
			mv.TrainCtx = ms.TrainCtx
			mv.ObservedCtx = ms.ObservedCtx
			mv.Drift = ms.Drift
			mv.DriftDetails = ms.DriftDetails
			mv.PendingVerify = ms.PendingVerify
			mv.LastOverflowCtx = ms.LastOverflowCtx
			mv.LastOverflowAt = ms.LastOverflowAt
		}
		if mv.Drift {
			view.Drift = true
		}
		view.Models = append(view.Models, mv)
	}
	st.mu.Unlock()
	return view
}

// servingSummary is the compact per-backend serving state /health
// carries (section 28.7).
func (d *Dispatcher) servingSummary() map[string]any {
	out := map[string]any{}
	for _, name := range d.cfg.BackendNames() {
		if d.cfg.Backends[name].Serving == nil {
			continue
		}
		d.refreshServing(name, false)
		view := d.servingView(name)
		models := map[string]any{}
		for _, mv := range view.Models {
			models[mv.Model] = map[string]any{
				"drift": mv.Drift, "loaded": mv.Loaded,
				"observed_ctx": mv.ObservedCtx, "train_ctx": mv.TrainCtx,
			}
		}
		out[name] = map[string]any{"drift": view.Drift, "models": models}
	}
	return out
}

func (d *Dispatcher) handleServingGet(w http.ResponseWriter, r *http.Request) {
	if !d.requireAdmin(w, r) {
		return
	}
	views := map[string]servingBackendView{}
	for _, name := range d.cfg.BackendNames() {
		if d.cfg.Backends[name].Serving == nil {
			continue
		}
		d.refreshServing(name, false)
		views[name] = d.servingView(name)
	}
	writeJSON(w, http.StatusOK, map[string]any{"serving": views})
}

func (d *Dispatcher) handleServingApply(w http.ResponseWriter, r *http.Request) {
	if !d.requireAdmin(w, r) {
		return
	}
	var body struct {
		Backend string `json:"backend"`
		LoadNow bool   `json:"load_now"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Backend == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "body must be {\"backend\": \"<name>\", \"load_now\": bool}"})
		return
	}
	res, err := d.applyServing(body.Backend, body.LoadNow)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (d *Dispatcher) handleServingRevert(w http.ResponseWriter, r *http.Request) {
	if !d.requireAdmin(w, r) {
		return
	}
	var body struct {
		Backend string `json:"backend"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Backend == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "body must be {\"backend\": \"<name>\"}"})
		return
	}
	res, err := d.revertServing(body.Backend)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (d *Dispatcher) handleServingPreset(w http.ResponseWriter, r *http.Request) {
	if !d.requireAdmin(w, r) {
		return
	}
	backend := r.URL.Query().Get("backend")
	bcfg, ok := d.cfg.Backends[backend]
	if !ok || bcfg.Serving == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("backend %q has no serving block", backend)})
		return
	}
	if bcfg.Serving.Tier == "manual" {
		w.Header().Set("X-Gondola-Launch-Line", servingLaunchLine(bcfg))
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(renderPresetFromDesired(d.effectiveDesired(backend))))
}
