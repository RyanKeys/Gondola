package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const version = "0.19.0"

// statusClientClosedRequest is 499, the de-facto client-closed-
// request code (nginx convention): the status recorded when the
// client cancelled and the backend is not at fault (section
// 30.4). net/http has no constant for it.
const statusClientClosedRequest = 499

// Dispatcher is the running proxy.
type Dispatcher struct {
	cfg      *Config
	modes    *ModeManager
	waker    *waker
	client   *http.Client // no timeout: generation streams are long-lived
	activity *activityLog
	groups   map[string]*groupState // engine groups (section 25)
	cfgPath  string                 // config file on disk, for the web UI editor (section 15)
	inflight *inflightCounter       // routed-but-unfinished requests per backend (section 26)
	now      *inflightRegistry      // in-flight snapshot for /admin/now (status spec Part C)
	admit    *admissionController   // per-backend token-budget admission queues (section 30)
	sigCache signalCache            // shadow signal snapshots (section 26)
	failures *failureTracker        // recent routing failures for auto scoring
	metrics  *decisionMetrics       // bounded recent auto-decision aggregates (section 33)
	serving  *servingTracker        // llama.cpp router serving state (section 28)
	warm     *warmer                // warm residency loop state (section 24)
	releases *modeExitReleases      // mode-exit release queue and traffic gates (section 29)
	routeMu  sync.Mutex             // makes live auto scoring + queue reservation atomic

	// probeClient and wakeProbeClient are reused for reachability
	// probes instead of building a client per wake call (section
	// 32.3). Both are bounded; the proxy client above stays
	// unbounded.
	probeClient     *http.Client
	wakeProbeClient *http.Client
}

func NewDispatcher(cfg *Config) *Dispatcher {
	d := &Dispatcher{
		cfg:      cfg,
		modes:    NewModeManager(cfg, NewStateStore(cfg.Server.StateFile)),
		waker:    newWaker(),
		client:   &http.Client{},
		activity: newActivityLog(),
		groups:   buildGroups(cfg),
		inflight: newInflightCounter(),
		now:      newInflightRegistry(),
		failures: newFailureTracker(),
		metrics:  newDecisionMetrics(),
		serving:  newServingTracker(cfg),
		warm:     newWarmer(cfg),
		releases: newModeExitReleases(cfg),
	}
	d.probeClient = &http.Client{Timeout: 2 * time.Second}
	d.wakeProbeClient = &http.Client{Timeout: 3 * time.Second}
	d.admit = newAdmissionController(cfg, d.inflight, d.now)
	d.admit.logf = d.logf
	d.releases.kick = func() { go d.releaseTick() }
	// Resolve the starting mode before installing the section 29
	// transition hook: startup itself releases nothing, including
	// a TTL that expired while the process was down. Every
	// transition observed after this point — explicit set or TTL
	// expiry — queues its exits.
	_, _ = d.modes.Current()
	d.modes.onChange = d.queueModeExitReleases
	return d
}

func (d *Dispatcher) logf(format string, args ...any) {
	fmt.Printf("[%s] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// failoverAfterError attempts one failover after a pre-response forwarding
// failure on a live-auto route. It returns true if it handled the response.
func (d *Dispatcher) failoverAfterError(w http.ResponseWriter, r *http.Request, modeName, model, role string, inTok, outCap int, path string, raw []byte, preview string, t0 time.Time, cls *classification, prioClass priorityClass, clampFired bool, clampCap, clampClientCap int, failed Decision, reason string) bool {
	modeNameCur, mode := d.modes.Current()
	policy, isAuto := mode.autoPolicy()
	if !isAuto || r.Header.Get("X-Backend") != "" {
		return false
	}
	// Re-score excluding the failed backend.
	priors := d.outputPriors(policy)
	sigs := d.withResidencyCredit(d.snapshotSignals(), policy)
	sigs = d.applyFailurePenalties(sigs, policy)
	if s, ok := sigs[failed.Backend]; ok {
		s.Up = false
		s.FailurePenaltySec += policy.FailurePenaltySec
		s.RecentFailures++
		sigs[failed.Backend] = s
	}
	liveDec := d.cfg.liveAutoDecision(mode, model, role, outCap, priors, sigs)
	alt, steered := decisionFromAuto(liveDec, failed, model)
	if !steered || alt.Backend == "" || alt.Backend == failed.Backend {
		return false
	}
	// Bounded one-shot retry: forward to alternate backend with a fresh
	// request body. This is a best-effort failover; admission/inflight were
	// already accounted for the original backend in the caller.
	d.logf("FAILOVER mode=%s model=%s from=%s to=%s reason=%q", modeNameCur, model, failed.Backend, alt.Backend, reason)
	bcfg := d.cfg.Backends[alt.Backend]
	if bcfg.IsOpenAI() && path != "/v1/chat/completions" {
		return false
	}
	if bcfg.Group != "" {
		unlock := d.lockGroup(alt.Backend)
		defer unlock()
		if err := d.ensureResident(alt.Backend); err != nil {
			d.noteBackendFailure(alt.Backend)
			return false
		}
	}
	if !d.ensureUp(alt.Backend, mode) {
		d.noteBackendFailure(alt.Backend)
		return false
	}
	body := raw
	if alt.Rewritten {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err == nil {
			m["model"] = alt.ServedModel
			if nb, err := json.Marshal(m); err == nil {
				body = nb
			}
		}
	}
	base := strings.TrimRight(bcfg.URL, "/")
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, base+path, bytes.NewReader(body))
	if err != nil {
		return false
	}
	for k, vs := range r.Header {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "content-length" || lk == "x-backend" || lk == "x-priority" {
			continue
		}
		for _, v := range vs {
			upReq.Header.Add(k, v)
		}
	}
	if bcfg.IsOpenAI() && bcfg.APIKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+bcfg.APIKey)
	}
	upReq.ContentLength = int64(len(body))
	resp, err := d.client.Do(upReq)
	if err != nil {
		d.noteBackendFailure(alt.Backend)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		d.noteBackendFailure(alt.Backend)
		d.noteBackendServiceDown(alt.Backend)
		// drain body
		_, _ = io.Copy(io.Discard, resp.Body)
		return false
	}
	ttfbMs := time.Since(t0).Milliseconds()
	d.logf("ROUTE mode=%s model=%s -> %s path=%s status=%d ttfb_ms=%d (failover from %s)",
		modeName, model, alt.Backend, path, resp.StatusCode, ttfbMs, failed.Backend)
	entryID := d.activity.add(activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: alt.ServedModel, Backend: alt.Backend, Path: path, Status: resp.StatusCode, Rewritten: alt.Rewritten, Ms: ttfbMs, Input: preview, Detail: "failover from " + failed.Backend})
	autoLine, autoActivity := formatAuto(modeName, autoRequest{Requested: model, Role: role, EstInputTokens: inTok, EstOutputTokens: outCap, OutputPrior: priors}, liveDec, alt, steered)
	d.logf("%s", autoLine)
	d.activity.setShadow(entryID, autoActivity)
	for k, vs := range resp.Header {
		lk := strings.ToLower(k)
		if lk == "content-length" || lk == "transfer-encoding" || lk == "connection" {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return true
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			return true
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Routes returns the HTTP handler for the whole surface (SPEC.md 7).
func (d *Dispatcher) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/chat", func(w http.ResponseWriter, r *http.Request) { d.proxy(w, r, "/api/chat") })
	mux.HandleFunc("POST /api/generate", func(w http.ResponseWriter, r *http.Request) { d.proxy(w, r, "/api/generate") })
	mux.HandleFunc("POST /api/embed", func(w http.ResponseWriter, r *http.Request) { d.proxy(w, r, "/api/embed") })
	mux.HandleFunc("POST /api/embeddings", func(w http.ResponseWriter, r *http.Request) { d.proxy(w, r, "/api/embeddings") })
	mux.HandleFunc("POST /api/show", func(w http.ResponseWriter, r *http.Request) { d.proxy(w, r, "/api/show") })
	mux.HandleFunc("GET /api/ps", func(w http.ResponseWriter, r *http.Request) { d.proxy(w, r, "/api/ps") })
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) { d.proxy(w, r, "/v1/chat/completions") })
	mux.HandleFunc("POST /v1/embeddings", func(w http.ResponseWriter, r *http.Request) { d.proxy(w, r, "/v1/embeddings") })
	mux.HandleFunc("GET /api/tags", d.handleTags)
	mux.HandleFunc("GET /v1/models", d.handleV1Models)
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		mode, _ := d.modes.Current()
		writeJSON(w, http.StatusOK, map[string]any{"version": version, "mode": mode})
	})
	mux.HandleFunc("GET /health", d.handleHealth)
	mux.HandleFunc("GET /metrics", d.handleMetrics)
	mux.HandleFunc("GET /mode", d.handleModeGet)
	mux.HandleFunc("POST /mode", d.handleModePost)
	mux.HandleFunc("GET /modes", d.handleModes)
	mux.HandleFunc("GET /ui", d.handleUI)
	mux.HandleFunc("GET /admin/activity", d.handleActivity)
	mux.HandleFunc("GET /admin/now", d.handleNow)
	mux.HandleFunc("GET /admin/config", d.handleConfigGet)
	mux.HandleFunc("PUT /admin/config", d.handleConfigPut)
	mux.HandleFunc("GET /admin/settings", d.handleSettingsGet)
	mux.HandleFunc("PUT /admin/settings", d.handleSettingsPut)
	mux.HandleFunc("POST /admin/restart", d.handleRestart)
	mux.HandleFunc("GET /admin/serving", d.handleServingGet)
	mux.HandleFunc("POST /admin/serving/apply", d.handleServingApply)
	mux.HandleFunc("POST /admin/serving/revert", d.handleServingRevert)
	mux.HandleFunc("GET /admin/serving/preset", d.handleServingPreset)
	return mux
}

func (d *Dispatcher) handleHealth(w http.ResponseWriter, r *http.Request) {
	mode, _ := d.modes.Current()
	backends := map[string]bool{}
	probe := &http.Client{Timeout: 2 * time.Second}
	for _, name := range d.cfg.BackendNames() {
		backends[name] = reachable(probe, d.cfg.Backends[name])
	}
	out := map[string]any{"ok": true, "mode": mode, "backends": backends}
	// Serving drift rides along when any backend is
	// serving-managed (section 28.7).
	if summary := d.servingSummary(); len(summary) > 0 {
		out["serving"] = summary
	}
	writeJSON(w, http.StatusOK, out)
}

func (d *Dispatcher) handleModeGet(w http.ResponseWriter, r *http.Request) {
	mode, _ := d.modes.Current()
	out := map[string]any{"mode": mode}
	if left := d.modes.ExpiresIn(); left >= 0 {
		out["expires_in_s"] = int(left.Seconds())
	}
	writeJSON(w, http.StatusOK, out)
}

func (d *Dispatcher) handleModePost(w http.ResponseWriter, r *http.Request) {
	if !d.requireAdmin(w, r) {
		return
	}
	var body struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "body must be {\"mode\": \"<name>\"}"})
		return
	}
	if err := d.modes.Set(body.Mode); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": err.Error(), "modes": d.cfg.ModeNames(),
		})
		return
	}
	d.logf("MODE set -> %s", body.Mode)
	d.activity.add(activityEntry{Kind: "mode", Mode: body.Mode, Detail: "mode set via API"})
	go d.wakeAhead(body.Mode)
	writeJSON(w, http.StatusOK, map[string]any{"mode": body.Mode})
}

func (d *Dispatcher) handleModes(w http.ResponseWriter, r *http.Request) {
	type modeView struct {
		Default         string            `json:"default"`
		Wake            bool              `json:"wake"`
		PinDefaultModel bool              `json:"pin_default_model"`
		TTL             string            `json:"ttl,omitempty"`
		Roles           map[string]string `json:"roles,omitempty"`
	}
	out := map[string]modeView{}
	summaries := map[string]string{}
	infos := map[string]modeInfo{}
	for _, name := range d.cfg.ModeNames() {
		m := d.cfg.Modes[name]
		out[name] = modeView{m.Default, m.Wake, m.PinDefaultModel, m.TTL, m.Roles}
		infos[name] = describeMode(d.cfg, name)
		summaries[name] = infos[name].Summary
	}
	writeJSON(w, http.StatusOK, map[string]any{"modes": out, "summaries": summaries, "info": infos})
}

func (d *Dispatcher) handleTags(w http.ResponseWriter, r *http.Request) {
	merged := []json.RawMessage{}
	probe := &http.Client{Timeout: 3 * time.Second}
	for _, name := range d.cfg.BackendNames() {
		base := strings.TrimRight(d.cfg.Backends[name].URL, "/")
		resp, err := probe.Get(base + "/api/tags")
		if err != nil {
			continue
		}
		func() {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return
			}
			var tags struct {
				Models []json.RawMessage `json:"models"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&tags); err == nil {
				merged = append(merged, tags.Models...)
			}
		}()
	}
	if merged == nil {
		merged = []json.RawMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": merged})
}

func (d *Dispatcher) handleV1Models(w http.ResponseWriter, r *http.Request) {
	ids := []string{}
	for _, name := range d.cfg.BackendNames() {
		ids = append(ids, d.cfg.Backends[name].DefaultModel)
	}
	for _, name := range d.cfg.BackendNames() {
		ids = append(ids, name)
	}
	roles := make([]string, 0, len(d.cfg.Roles))
	for role := range d.cfg.Roles {
		roles = append(roles, role)
	}
	// deterministic order for roles
	for i := 0; i < len(roles); i++ {
		for j := i + 1; j < len(roles); j++ {
			if roles[j] < roles[i] {
				roles[i], roles[j] = roles[j], roles[i]
			}
		}
	}
	ids = append(ids, roles...)
	data := make([]map[string]string, 0, len(ids))
	for _, id := range ids {
		data = append(data, map[string]string{"id": id, "object": "model"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// proxy routes one generation request (SPEC.md sections 5-6).
func (d *Dispatcher) proxy(w http.ResponseWriter, r *http.Request, path string) {
	t0 := time.Now()
	modeName, mode := d.modes.Current()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unreadable body"})
		return
	}
	model := ""
	if len(raw) > 0 {
		var probe struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &probe)
		model = probe.Model
	}
	preview := inputPreview(raw)
	// Model auto-selection (section 27): in a `policy: auto` mode, a
	// request that named nothing — model absent, empty, or "auto" —
	// on a chat-shaped path, unpinned, is classified into a role
	// class, and that class is what routes (Resolve, then the
	// section 26 scorer, see it as a role request). A named model or
	// role, a pin, and every other path are untouched: routeModel
	// stays the requested model and routing is exactly v0.12.0.
	routeModel := model
	var cls *classification
	if policy, isAuto := mode.autoPolicy(); isAuto && r.Header.Get("X-Backend") == "" &&
		(model == "" || model == "auto") &&
		(path == "/v1/chat/completions" || path == "/api/chat" || path == "/api/generate") {
		res := d.cfg.classifyRequest(policy, parseClassifyInput(raw, r.Header.Get("X-Min-Class")))
		if res.Class != "" {
			cls = &res
			routeModel = res.Class
			d.logf("%s", formatClassify(model, res))
		}
	}
	dec, err := d.cfg.Resolve(routeModel, r.Header.Get("X-Backend"), mode)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	shadowRole := ""
	if _, isRole := d.cfg.Roles[routeModel]; isRole {
		shadowRole = routeModel
	}
	// Priority (section 30.2): the request's queue class — role
	// default or X-Priority override — resolved here, from the
	// role the caller named (or the section 27 class), before any
	// rewrite. It orders admission only; it is recorded in the
	// registry entry so a waiting request's class is visible.
	prioClass := requestPriorityClass(d.cfg, r, routeModel, cls)
	// Background output clamp (section 31.1): a background-class
	// request's output cap is bounded here — after the route and
	// the class are resolved, before estimation — so the section
	// 26 scorer, the section 30 admission charge, and the
	// registry all price the request as clamped, never the cap
	// its client fantasised about. The rewrite touches the cap
	// fields only (clamp.go); the model, the backend, and the
	// prompt bytes are untouched, and the fire is logged below
	// once the route is final.
	clampFired := false
	clampCap, clampClientCap := 0, 0
	if prioClass == classBackground && isGenerationPath(path) {
		capRole := shadowRole
		if capRole == "" && cls != nil {
			capRole = cls.Class
		}
		if cap, exempt := d.cfg.backgroundCapFor(capRole); !exempt {
			var out clampOutcome
			raw, out = applyBackgroundClamp(raw, path, cap)
			clampFired, clampCap, clampClientCap = out.fired, out.cap, out.clientCap
		}
	}
	inTok, outCap := estimateRequestTokens(raw)
	// Live auto steering (section 26.10): when the CURRENT mode
	// declares `policy: auto` and no X-Backend pin orders the route,
	// the policy's scorer — evaluated here, on the request path,
	// from a signal snapshot — picks the backend, and dec is
	// replaced by its verdict. Verdicts that decline to choose keep
	// the Resolve decision above, untouched. From here on dec is
	// final and flows through the ordinary path: a steered grouped
	// backend gets the section 25 ensure/swap below, a steered
	// sleeping backend the ordinary wake, and a failed swap or an
	// unreachable backend fails loudly with no fallback.
	var autoLine, autoActivity string
	liveAuto := false
	reserved := ""
	defer func() {
		if reserved != "" {
			d.inflight.unreserve(reserved)
		}
	}()
	if _, isAuto := mode.autoPolicy(); isAuto && r.Header.Get("X-Backend") == "" {
		// Serialize only scoring and reservation, never generation
		// or admission waiting: the next decision must see this one.
		d.routeMu.Lock()
		liveAuto = true
		policy, _ := mode.autoPolicy()
		// Section 26.11a: the request's cap is only a ceiling; the
		// expected output per candidate comes from the measured
		// output prior in the activity ring.
		priors := d.outputPriors(policy)
		liveReq := autoRequest{
			Requested: routeModel, Role: shadowRole,
			EstInputTokens: inTok, EstOutputTokens: outCap,
			OutputPrior: priors,
		}
		sigs := d.withResidencyCredit(d.snapshotSignals(), policy)
		sigs = d.applyFailurePenalties(sigs, policy)
		start := time.Now()
		liveDec := d.cfg.liveAutoDecision(mode, routeModel, shadowRole, outCap, priors, sigs)
		latency := time.Since(start)
		steeredDec, steered := decisionFromAuto(liveDec, dec, routeModel)
		d.metrics.record(decisionRecord{
			Mode: modeName, Requested: routeModel,
			Backend: steeredDec.Backend, Model: steeredDec.ServedModel,
			Agreed: !steered, Steered: steered,
			FailureSec: chosenFailureSec(liveDec), Latency: latency,
			Candidates: liveDec.Candidates, NoCandidate: liveDec.NoCandidate,
			KeepActual: liveDec.KeepActual,
		})
		autoLine, autoActivity = formatAuto(modeName, liveReq, liveDec, steeredDec, steered)
		dec = steeredDec
		d.inflight.reserve(dec.Backend)
		reserved = dec.Backend
		d.routeMu.Unlock()
	} else {
		d.inflight.reserve(dec.Backend)
		reserved = dec.Backend
	}
	shadowReq := autoRequest{
		Requested: model, Role: shadowRole,
		ActualBackend: dec.Backend, ActualServed: dec.ServedModel,
		HeaderPin:      r.Header.Get("X-Backend") != "",
		EstInputTokens: inTok, EstOutputTokens: outCap,
	}
	// recordVerdict attaches the section 26 verdict to a recorded
	// route entry: the AUTO line and reason when this mode steered
	// live, otherwise the SHADOW verdict, evaluated off the response
	// path as before. In live mode the verdict already exists — it
	// decided the route — so it is recorded synchronously.
	recordVerdict := func(entryID uint64) {
		if liveAuto {
			d.logf("%s", autoLine)
			if entryID != 0 {
				text := autoActivity
				if cls != nil {
					// The activity entry records the section 27
					// class and rule alongside the auto verdict.
					text = fmt.Sprintf("classify: class=%s via=%s — %s", cls.Class, cls.Via, autoActivity)
				}
				d.activity.setShadow(entryID, text)
			}
			return
		}
		d.shadowLog(entryID, modeName, shadowReq)
	}
	// The in-flight registry (status spec Part C): the request is
	// queued from here — wake, swap, and connect all happen inside
	// that window — generating from the first response byte (the
	// copy loop below), and gone when this handler returns, on
	// completion or client disconnect alike. Observation only.
	// Admission (section 30.1): on a backend with a declared
	// budget, the request is in the section 26 counts from its
	// routing reservation above, and enters the admission token
	// sum when it is ADMITTED; until then it waits in the admission
	// queue, visible here as a queued registry entry carrying its
	// position. Backends without a budget skip the queue entirely
	// and are counted at once, exactly as before section 30.
	estSize := 0
	budgeted := d.admit.budget(dec.Backend) > 0
	if budgeted {
		estSize = d.admissionEstimate(mode, routeModel, shadowRole, dec.Backend, dec.ServedModel, inTok, outCap)
	}
	if clampFired {
		d.logf("CLAMP backend=%s model=%s class=background cap=%d client_cap=%d", dec.Backend, model, clampCap, clampClientCap)
	}
	nowID := d.now.add(inflightEntry{
		Requested: model, Role: shadowRole, Served: dec.ServedModel,
		Backend: dec.Backend, Path: path, Mode: modeName,
		InTok: inTok, OutCap: outCap, EstTokens: estSize,
		Class: prioClass.String(), Clamped: clampFired,
	})
	defer d.now.remove(nowID)
	// The section 29 traffic gate: held read-locked for the rest
	// of the handler, so a mode-exit release can never unload
	// this backend while the request is queued, waking, swapping,
	// or generating. A release already in progress makes this
	// request wait at the gate, visible above as a queued
	// registry entry; it then cold-loads exactly as it would have
	// on any unloaded backend.
	gate := d.releases.trafficGate(dec.Backend)
	gate.RLock()
	defer gate.RUnlock()
	// The upstream call's context: the client's own, until
	// admission on a budgeted backend replaces it with the
	// section 31.2 child context below.
	proxyCtx := r.Context()
	if budgeted {
		mayWake := mode.Wake && d.cfg.Backends[dec.Backend].MAC != ""
		probe := &http.Client{Timeout: 2 * time.Second}
		oversize, aerr := d.admit.acquire(r.Context(), dec.Backend, estSize, prioClass, mayWake, func() bool {
			return reachable(probe, d.cfg.Backends[dec.Backend])
		}, nowID)
		if aerr != nil {
			// Client cancelled while queued (sections 30.3
			// and 30.4): the deferred unreserve releases its
			// routing count; it was never proxied — and the
			// record says exactly that: a 499 route entry
			// whose Ms is the wait, and no response entry,
			// because there was no response. The client is
			// gone; there is nothing to write back to.
			waitMs := time.Since(t0).Milliseconds()
			d.logf("QUEUE-CANCEL backend=%s model=%s wait_ms=%d", dec.Backend, model, waitMs)
			entryID := d.activity.add(activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: dec.ServedModel, Backend: dec.Backend, Path: path, Status: statusClientClosedRequest, Rewritten: dec.Rewritten, Ms: waitMs, Detail: "client canceled while queued", Input: preview})
			recordVerdict(entryID)
			return
		}
		if oversize {
			d.logf("ADMIT-OVERSIZE backend=%s est_tokens=%d budget=%d", dec.Backend, estSize, d.admit.budget(dec.Backend))
		}
		d.inflight.admitReserved(dec.Backend)
		reserved = ""
		defer d.inflight.dec(dec.Backend)
		defer d.admit.release(dec.Backend, estSize)
		// Preempt-by-abort plumbing (section 31.2): the admitted
		// request's upstream context is a child of the client's,
		// with a Gondola-held cancel, registered against the
		// registry id for exactly the admitted lifetime — so the
		// admission controller can end this one generation, and
		// no other, if an interactive waiter crosses the abort
		// threshold behind it. Client cancellation still
		// propagates through the child, unchanged.
		upCtx, upCancel := context.WithCancel(r.Context())
		defer upCancel()
		d.admit.registerGen(nowID, dec.Backend, estSize, prioClass, dec.ServedModel, upCancel)
		defer d.admit.unregisterGen(nowID)
		proxyCtx = upCtx
	} else {
		d.inflight.admitReserved(dec.Backend)
		reserved = ""
		defer d.inflight.dec(dec.Backend)
	}
	// Warm residency's traffic guard (section 24.7) watches real
	// routed work per backend; the completion note in finish()
	// below refreshes the mark when the work actually ends.
	d.warm.noteTraffic(dec.Backend, dec.ServedModel, time.Now())
	if dec.Rewritten {
		d.logf("REWRITE model=%s -> %s (backend=%s mode=%s)", model, dec.ServedModel, dec.Backend, modeName)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err == nil {
			body["model"] = dec.ServedModel
			if nb, err := json.Marshal(body); err == nil {
				raw = nb
			}
		}
	}
	bcfg := d.cfg.Backends[dec.Backend]
	if bcfg.Serving != nil {
		// Serving applies drain on this model (section 28.6):
		// count the request against the served model, not just
		// the backend.
		d.serving.incModel(dec.Backend, dec.ServedModel)
		defer d.serving.decModel(dec.Backend, dec.ServedModel)
	}
	if bcfg.IsOpenAI() && path != "/v1/chat/completions" {
		// Section 23.2: an openai backend serves chat completions
		// only. Anything else fails loudly — never a silent
		// translation between dialects.
		d.logf("ROUTE mode=%s model=%s -> %s DIALECT-MISMATCH path=%s", modeName, model, dec.Backend, path)
		entryID := d.activity.add(activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: dec.ServedModel, Backend: dec.Backend, Path: path, Status: http.StatusBadRequest, Rewritten: dec.Rewritten, Ms: time.Since(t0).Milliseconds(), Detail: "dialect mismatch", Input: preview})
		recordVerdict(entryID)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("backend %s speaks the openai dialect; only /v1/chat/completions is proxied to openai backends", dec.Backend)})
		return
	}
	if bcfg.Group != "" {
		// Engine groups (section 25): hold the group lock for the
		// whole request, and make the target backend the group's
		// resident engine before probing reachability — a
		// non-resident grouped backend is down until the swap
		// starts it, so ensureUp would report it unreachable.
		unlock := d.lockGroup(dec.Backend)
		defer unlock()
		if err := d.ensureResident(dec.Backend); err != nil {
			entryID := d.activity.add(activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: dec.ServedModel, Backend: dec.Backend, Path: path, Status: http.StatusBadGateway, Rewritten: dec.Rewritten, Ms: time.Since(t0).Milliseconds(), Detail: "engine swap failed", Input: preview})
			recordVerdict(entryID)
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
	}
	if !d.ensureUp(dec.Backend, mode) {
		d.logf("ROUTE mode=%s model=%s -> %s FAILED (unreachable, wake allowed=%v)", modeName, model, dec.Backend, mode.Wake)
		entryID := d.activity.add(activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: dec.ServedModel, Backend: dec.Backend, Path: path, Status: http.StatusBadGateway, Rewritten: dec.Rewritten, Ms: time.Since(t0).Milliseconds(), Detail: "backend unreachable", Input: preview})
		recordVerdict(entryID)
		d.noteBackendFailure(dec.Backend)
		if d.failoverAfterError(w, r, modeName, model, shadowRole, inTok, outCap, path, raw, preview, t0, cls, prioClass, clampFired, clampCap, clampClientCap, dec, "backend unreachable") {
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "backend unreachable: " + dec.Backend})
		return
	}
	base := strings.TrimRight(d.cfg.Backends[dec.Backend].URL, "/")
	upReq, err := http.NewRequestWithContext(proxyCtx, r.Method, base+path, bytes.NewReader(raw))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	for k, vs := range r.Header {
		lk := strings.ToLower(k)
		// X-Backend and X-Priority are gondola's own signals
		// (sections 6 and 30.2): consumed here, never forwarded
		// upstream.
		if lk == "host" || lk == "content-length" || lk == "x-backend" || lk == "x-priority" {
			continue
		}
		for _, v := range vs {
			upReq.Header.Add(k, v)
		}
	}
	if bcfg.IsOpenAI() && bcfg.APIKey != "" {
		// The key is gondola's credential to the backend (section
		// 23.2): it replaces any client-supplied Authorization.
		upReq.Header.Set("Authorization", "Bearer "+bcfg.APIKey)
	}
	upReq.ContentLength = int64(len(raw))
	resp, err := d.client.Do(upReq)
	if err != nil {
		if ms, aborted := d.admit.genAbort(nowID); aborted && r.Context().Err() == nil {
			// Preempt-by-abort (section 31.2): Gondola ended
			// this generation before a byte was written, in
			// favour of an interactive waiter. The client is
			// still here — Gondola ended the request, not the
			// client — so the section 30.4 context test does
			// not classify it, and the answer is explicit:
			// 499 and the abort label, in the body and in the
			// record alike, with no response entry.
			entryID := d.activity.add(activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: dec.ServedModel, Backend: dec.Backend, Path: path, Status: statusClientClosedRequest, Rewritten: dec.Rewritten, Ms: ms, Detail: "aborted for interactive priority", Input: preview})
			recordVerdict(entryID)
			writeJSON(w, statusClientClosedRequest, map[string]any{"error": "generation aborted for interactive priority"})
			return
		}
		if r.Context().Err() != nil {
			// Client cancelled while generating (section
			// 30.4): the upstream request died because the
			// client's context did, not because the backend
			// failed. The mechanical test is the client's
			// context at the moment of the error. Record
			// the cancellation under its own label; the
			// client is gone, so nothing is written back.
			d.logf("ROUTE mode=%s model=%s -> %s CANCELED %v", modeName, model, dec.Backend, err)
			entryID := d.activity.add(activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: dec.ServedModel, Backend: dec.Backend, Path: path, Status: statusClientClosedRequest, Rewritten: dec.Rewritten, Ms: time.Since(t0).Milliseconds(), Detail: "client canceled while generating", Input: preview})
			recordVerdict(entryID)
			return
		}
		d.logf("ROUTE mode=%s model=%s -> %s CONNECT-FAIL %v", modeName, model, dec.Backend, err)
		entryID := d.activity.add(activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: dec.ServedModel, Backend: dec.Backend, Path: path, Status: http.StatusBadGateway, Rewritten: dec.Rewritten, Ms: time.Since(t0).Milliseconds(), Detail: "backend connect failed", Input: preview})
		recordVerdict(entryID)
		d.noteBackendFailure(dec.Backend)
		if d.failoverAfterError(w, r, modeName, model, shadowRole, inTok, outCap, path, raw, preview, t0, cls, prioClass, clampFired, clampCap, clampClientCap, dec, "backend connect failed") {
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "backend connect failed"})
		return
	}
	// Pre-response 5xx from backend is treated as forwarding failure:
	// record/penalize and attempt one bounded failover before streaming.
	if resp.StatusCode >= 500 {
		ttfbMs := time.Since(t0).Milliseconds()
		d.logf("ROUTE mode=%s model=%s -> %s path=%s status=%d ttfb_ms=%d (upstream 5xx)", modeName, model, dec.Backend, path, resp.StatusCode, ttfbMs)
		entryID := d.activity.add(activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: dec.ServedModel, Backend: dec.Backend, Path: path, Status: resp.StatusCode, Rewritten: dec.Rewritten, Ms: ttfbMs, Detail: "backend 5xx", Input: preview})
		recordVerdict(entryID)
		d.noteBackendFailure(dec.Backend)
		d.noteBackendServiceDown(dec.Backend)
		// drain then close so failover can make a new request cleanly
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if d.failoverAfterError(w, r, modeName, model, shadowRole, inTok, outCap, path, raw, preview, t0, cls, prioClass, clampFired, clampCap, clampClientCap, dec, "backend 5xx") {
			return
		}
		// No failover possible: replay the 5xx as a plain error response.
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "backend error", "status": resp.StatusCode})
		return
	}
	defer resp.Body.Close()
	ttfbMs := time.Since(t0).Milliseconds()
	d.logf("ROUTE mode=%s model=%s -> %s path=%s status=%d ttfb_ms=%d",
		modeName, model, dec.Backend, path, resp.StatusCode, ttfbMs)
	entryID := d.activity.add(activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: dec.ServedModel, Backend: dec.Backend, Path: path, Status: resp.StatusCode, Rewritten: dec.Rewritten, Ms: ttfbMs, Input: preview})
	recordVerdict(entryID)
	// Response completion (section 27.9): when the body has fully
	// streamed back, the route entry is finalized and a paired
	// "response" entry records the measured outcome. finish runs
	// only after delivery ends, on either exit from the copy loop,
	// so it can never delay or alter the response.
	routeEntry := activityEntry{Kind: "route", Mode: modeName, Requested: model, Served: dec.ServedModel, Backend: dec.Backend, Path: path, Status: resp.StatusCode, Rewritten: dec.Rewritten}
	tail := &tailBuf{max: 64 * 1024}
	firstByteMs := int64(-1)
	chunks := 0
	finish := func(streamErr error) {
		totalMs := time.Since(t0).Milliseconds()
		if ms, aborted := d.admit.genAbort(nowID); aborted && streamErr != io.EOF && r.Context().Err() == nil {
			// Preempt-by-abort (section 31.2): Gondola ended
			// this generation mid-stream. What the client
			// already received simply stops — no terminal
			// chunk, no invented finish — and the route entry
			// records the abort under its own label, its Ms
			// the admission-to-abort span. No response entry
			// is created: there was no response, and the
			// partial token count must not enter the section
			// 26.11a output priors. (A stream that reached
			// EOF genuinely completed, abort flag or not, and
			// takes the ordinary path below.)
			d.activity.markAborted(entryID, ms)
			d.warm.noteTraffic(routeEntry.Backend, routeEntry.Served, time.Now())
			return
		}
		if r.Context().Err() != nil {
			// Client cancelled while generating (section
			// 30.4): the stream ended because the client
			// left, not because the backend failed. The
			// response entry carries the cancellation
			// label instead of a completion summary; the
			// route entry keeps the backend's real status.
			routeEntry.Detail = "client canceled while generating"
			d.logf("ROUTE mode=%s model=%s -> %s CANCELED", modeName, model, dec.Backend)
		}
		tp := observeThroughput(path, tail.Bytes(), totalMs, firstByteMs)
		d.activity.complete(entryID, totalMs, tp)
		d.activity.addResponse(routeEntry, totalMs, tp, chunks)
		if resp.StatusCode == http.StatusBadRequest && bcfg.Serving != nil {
			// A llama.cpp context-overflow 400 carries the
			// serving context size in its body: the passive
			// drift signal of section 28.7. Recording happens
			// here, after delivery, so it can never delay or
			// alter the response.
			if n, ok := parseExceedCtx(tail.Bytes()); ok {
				d.recordServingCtx(dec.Backend, dec.ServedModel, n)
			}
		}
		d.warm.noteTraffic(routeEntry.Backend, routeEntry.Served, time.Now())
	}
	for k, vs := range resp.Header {
		lk := strings.ToLower(k)
		if lk == "content-length" || lk == "transfer-encoding" || lk == "connection" {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				finish(werr)
				return
			}
			chunks++
			if firstByteMs < 0 {
				firstByteMs = time.Since(t0).Milliseconds()
				d.now.markGenerating(nowID)
			}
			tail.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			finish(rerr)
			return
		}
	}
}
