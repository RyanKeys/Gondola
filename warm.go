package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Warm residency (SPEC.md section 24): gondola keeps a configured
// set of models loaded on each llama.cpp router backend, so a
// routed request skips the cold load. A single background loop
// asserts residency through the router's own API — GET /models
// to observe, POST /models/load to load — and never generates
// tokens, never wakes a backend, never unloads anything, and
// never touches the request path. The fleet's routers are the
// section 23 openai-dialect backends; a warm list anywhere else
// is a config error (section 24.2).

const (
	// warmTickInterval is the loop cadence (section 24.3). It is
	// also the only retry cadence: a failed assertion waits for
	// the next pass.
	warmTickInterval = 60 * time.Second
	// warmTrafficGuard is the traffic-safety window (section
	// 24.7): a backend that served a different model this
	// recently is skipped, so a warm load never evicts a model
	// batch work is still using through its inter-request gaps.
	warmTrafficGuard = 5 * time.Minute
	// warmUnsupportedNoteInterval bounds the activity-feed
	// notice for a backend that turns out not to be a router
	// (section 24.9): once per backend per hour.
	warmUnsupportedNoteInterval = time.Hour
)

// warmProbeClient bounds the loop's observation calls (router
// /models reads and dialect probes). The load call gets its own
// longer bound in warmLoadClient: loading a model takes tens of
// seconds, and neither client is the unbounded proxy client.
var (
	warmProbeClient = &http.Client{Timeout: 3 * time.Second}
	warmLoadClient  = &http.Client{Timeout: 120 * time.Second}
	// warmReadbackInterval spaces the post-load readback polls
	// (section 24.3). A variable so tests can shrink it.
	warmReadbackInterval = 2 * time.Second
)

// errNotRouter marks a backend whose /models does not answer
// with the llama.cpp router shape: it is an OpenAI server, but
// not a router, so there is no load endpoint to assert through.
var errNotRouter = errors.New("backend does not expose the llama.cpp router /models endpoint")

// warmModelState is one (backend, model) pair's residency state.
type warmModelState struct {
	Resident     bool
	LastAsserted *time.Time
	LastError    string
}

// warmBackendState is one backend's loop state. Unsupported is
// set once the backend proves not to be a router; the backend
// is then skipped for warming (routing to it is unaffected).
type warmBackendState struct {
	Models      map[string]*warmModelState
	Unsupported bool

	lastUnsupportedNote time.Time
}

// warmTrafficMark records the last model a backend served for a
// real request, and when, for the section 24.7 traffic guard.
type warmTrafficMark struct {
	model string
	at    time.Time
}

// warmer holds all warm-residency runtime state. The zero-value
// concerns (maps) are set up by newWarmer from the config.
type warmer struct {
	mu       sync.Mutex
	backends map[string]*warmBackendState
	traffic  map[string]warmTrafficMark
}

func newWarmer(cfg *Config) *warmer {
	w := &warmer{
		backends: map[string]*warmBackendState{},
		traffic:  map[string]warmTrafficMark{},
	}
	for _, name := range cfg.BackendNames() {
		b := cfg.Backends[name]
		if len(b.Warm) == 0 {
			continue
		}
		st := &warmBackendState{Models: map[string]*warmModelState{}}
		for _, m := range b.Warm {
			st.Models[m] = &warmModelState{}
		}
		w.backends[name] = st
	}
	return w
}

// noteTraffic records a real routed request against a backend.
// Called from the proxy path at request start and again at
// completion, so the traffic guard measures from the most
// recent moment the backend was actually working.
func (w *warmer) noteTraffic(backend, servedModel string, at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.traffic[backend] = warmTrafficMark{model: servedModel, at: at}
}

// markResident records a model as resident, confirmed by the
// router's own report at time now (by observation or readback
// after a load).
func (w *warmer) markResident(st *warmBackendState, model string, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ms := st.Models[model]; ms != nil {
		ms.Resident = true
		ms.LastError = ""
		t := now
		ms.LastAsserted = &t
	}
}

// markUnloaded clears a warm model's last-observed residency
// after section 29 unloads it, so the settings view does not keep
// claiming a model the router no longer holds.
func (w *warmer) markUnloaded(backend, model string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if st := w.backends[backend]; st != nil {
		if ms := st.Models[model]; ms != nil {
			ms.Resident = false
		}
	}
}

func (w *warmer) markUnsupported(st *warmBackendState) {
	w.mu.Lock()
	defer w.mu.Unlock()
	st.Unsupported = true
}

func (w *warmer) isUnsupported(st *warmBackendState) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return st.Unsupported
}

// warmRouterModel is one entry of a router's GET /models report.
type warmRouterModel struct {
	ID      string
	Loaded  bool
	Loading bool
}

// fetchRouterModels reads the router's model registry. A
// response that is not the router shape (missing endpoint,
// unparseable body, no data list) returns errNotRouter; other
// failures are ordinary transient errors.
func fetchRouterModels(client *http.Client, bcfg BackendCfg) ([]warmRouterModel, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(bcfg.URL, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	if bcfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+bcfg.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return nil, errNotRouter
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("router /models returned %s", resp.Status)
	}
	var body struct {
		Data *[]struct {
			ID     string `json:"id"`
			Status struct {
				Value string `json:"value"`
			} `json:"status"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Data == nil {
		return nil, errNotRouter
	}
	out := make([]warmRouterModel, 0, len(*body.Data))
	for _, m := range *body.Data {
		out = append(out, warmRouterModel{
			ID:      m.ID,
			Loaded:  m.Status.Value == "loaded",
			Loading: m.Status.Value == "loading",
		})
	}
	return out, nil
}

// postRouterModel calls one router model action ("load" or
// "unload") with the backend's API key when one is configured.
// A missing endpoint is errNotRouter, exactly as on the read.
func postRouterModel(client *http.Client, bcfg BackendCfg, action, model string) error {
	payload, _ := json.Marshal(map[string]string{"model": model})
	req, err := http.NewRequest(http.MethodPost,
		strings.TrimRight(bcfg.URL, "/")+"/models/"+action, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if bcfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+bcfg.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return errNotRouter
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("router /models/%s returned %s", action, resp.Status)
	}
	return nil
}

// warmLoop runs one pass immediately, then a pass every
// warmTickInterval for the life of the process. Started only
// from runServe: tests drive warmTick directly.
func (d *Dispatcher) warmLoop() {
	d.warmTick(time.Now())
	t := time.NewTicker(warmTickInterval)
	defer t.Stop()
	for now := range t.C {
		d.warmTick(now)
	}
}

// warmTick is one maintenance pass over every backend with a
// warm list. Eligibility follows the CURRENT mode, recomputed
// each pass. Every error stays inside the pass: it is logged
// and recorded in the loop's state, never surfaced to a
// request.
func (d *Dispatcher) warmTick(now time.Time) {
	// The same 60s maintenance pass retries section 29 releases
	// that were deferred for traffic, before warming what the
	// current mode keeps active.
	d.releaseTick()
	_, mode := d.modes.Current()
	for _, name := range d.cfg.BackendNames() {
		bcfg := d.cfg.Backends[name]
		if len(bcfg.Warm) == 0 {
			continue
		}
		if !d.cfg.modeActive(mode, name) {
			continue // mode-inactive: no traffic at all (24.6)
		}
		st := d.warm.backends[name]
		if st == nil {
			continue
		}
		if d.warm.isUnsupported(st) {
			d.noteUnsupported(name, st, now)
			continue
		}
		if bcfg.Group != "" && d.groupResident(bcfg.Group) != name {
			// Section 24.8: warm never triggers a group swap.
			d.logf("WARM-SKIP backend=%s reason=group-not-resident group=%s", name, bcfg.Group)
			continue
		}
		if d.inflight.get(name) > 0 {
			// Section 24.7: never swap a model out from under
			// live traffic.
			d.logf("WARM-SKIP backend=%s reason=inflight count=%d", name, d.inflight.get(name))
			continue
		}
		if !reachable(warmProbeClient, bcfg) {
			continue // asleep or down: skipped silently (24.5)
		}
		d.warmBackendTick(name, bcfg, st, now)
	}
}

// warmBackendTick asserts one reachable, eligible backend's
// warm set against its router's own report.
func (d *Dispatcher) warmBackendTick(name string, bcfg BackendCfg, st *warmBackendState, now time.Time) {
	models, err := fetchRouterModels(warmProbeClient, bcfg)
	if err != nil {
		if errors.Is(err, errNotRouter) {
			d.warm.markUnsupported(st)
			d.noteUnsupported(name, st, now)
			return
		}
		d.warmFail(name, st, "", fmt.Errorf("read router models: %w", err))
		return
	}
	present := make(map[string]warmRouterModel, len(models))
	for _, m := range models {
		present[m.ID] = m
	}
	for _, model := range bcfg.Warm {
		rm, ok := present[model]
		if !ok {
			// Section 24.9: a warm model the router does not
			// know is a configuration problem, logged per pass.
			d.warmFail(name, st, model, errors.New("model not present on backend"))
			continue
		}
		if rm.Loaded {
			d.warm.markResident(st, model, now)
			continue
		}
		if rm.Loading {
			continue // someone else is loading it; leave it alone
		}
		if mark, seen := d.warmTraffic(name); seen && mark.model != model &&
			now.Sub(mark.at) < warmTrafficGuard {
			// Section 24.7: the resident model just served real
			// work; a load would evict it on a single-slot
			// router. Wait for a quieter pass.
			d.logf("WARM-SKIP backend=%s model=%s reason=recent-traffic served=%s", name, model, mark.model)
			continue
		}
		if err := postRouterModel(warmLoadClient, bcfg, "load", model); err != nil {
			if errors.Is(err, errNotRouter) {
				d.warm.markUnsupported(st)
				d.noteUnsupported(name, st, now)
				return
			}
			d.warmFail(name, st, model, fmt.Errorf("load: %w", err))
			continue
		}
		// Confirm by readback: the model counts as resident
		// only when the router itself reports it loaded. The
		// router's status can lag the load by a few seconds
		// (observed live on Anton's router: the load returned
		// success while /models still showed the model
		// unloaded, then flipped), so the readback polls
		// briefly before the outcome is believed either way.
		resident := false
		var readErr error
		for attempt := 0; attempt < 4 && !resident; attempt++ {
			if attempt > 0 {
				time.Sleep(warmReadbackInterval)
			}
			after, err := fetchRouterModels(warmProbeClient, bcfg)
			if err != nil {
				readErr = err
				continue
			}
			readErr = nil
			for _, m := range after {
				if m.ID == model && m.Loaded {
					resident = true
				}
			}
		}
		if !resident {
			if readErr != nil {
				d.warmFail(name, st, model, fmt.Errorf("load sent; readback failed: %w", readErr))
			} else {
				d.warmFail(name, st, model, errors.New("load reported success but model not resident on readback"))
			}
			continue
		}
		d.warm.markResident(st, model, now)
		d.logf("WARM-LOAD backend=%s model=%s", name, model)
	}
}

// warmFail records an assertion failure in the loop's state and
// logs it. For a per-model failure the model is named; an empty
// model records the error on every warm model of the backend
// (a backend-level read failure).
func (d *Dispatcher) warmFail(backend string, st *warmBackendState, model string, err error) {
	d.warm.mu.Lock()
	if model != "" {
		if ms := st.Models[model]; ms != nil {
			ms.Resident = false
			ms.LastError = err.Error()
		}
	} else {
		for _, ms := range st.Models {
			ms.LastError = err.Error()
		}
	}
	d.warm.mu.Unlock()
	if model != "" {
		d.logf("WARM-FAIL backend=%s model=%s err=%v", backend, model, err)
	} else {
		d.logf("WARM-FAIL backend=%s err=%v", backend, err)
	}
}

// noteUnsupported records the hourly activity notice for a
// backend that proved not to be a router (section 24.9). The
// first call happens at detection, so the note lands
// immediately; later calls are throttled to one per hour.
func (d *Dispatcher) noteUnsupported(backend string, st *warmBackendState, now time.Time) {
	d.warm.mu.Lock()
	due := st.lastUnsupportedNote.IsZero() ||
		now.Sub(st.lastUnsupportedNote) >= warmUnsupportedNoteInterval
	if due {
		st.lastUnsupportedNote = now
	}
	d.warm.mu.Unlock()
	if !due {
		return
	}
	d.logf("WARM-UNSUPPORTED backend=%s: no llama.cpp router load endpoint; warm residency skipped for this backend", backend)
	d.activity.add(activityEntry{
		Kind: "warm", Backend: backend,
		Detail: "warm residency unsupported: backend does not expose the llama.cpp router load endpoint; skipped",
	})
}

func (d *Dispatcher) warmTraffic(backend string) (warmTrafficMark, bool) {
	d.warm.mu.Lock()
	defer d.warm.mu.Unlock()
	mark, ok := d.warm.traffic[backend]
	return mark, ok
}

// groupResident reports the resident backend of a group, or ""
// when residency is unknown. Warm uses it for the section 24.8
// skip; it never takes the group's swap lock.
func (d *Dispatcher) groupResident(group string) string {
	g, ok := d.groups[group]
	if !ok {
		return ""
	}
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	return g.resident
}

// --- settings view (section 24.10) ---

type warmModelView struct {
	Model        string     `json:"model"`
	Resident     bool       `json:"resident"`
	LastAsserted *time.Time `json:"last_asserted,omitempty"`
	LastError    string     `json:"last_error,omitempty"`
}

type warmBackendView struct {
	Models      []warmModelView `json:"models"`
	Unsupported bool            `json:"unsupported,omitempty"`
}

// warmView returns the per-backend warm state for
// /admin/settings: for each backend with a warm list, each
// model's last observed residency, last assertion, and last
// error, from the loop's state.
func (d *Dispatcher) warmView() map[string]warmBackendView {
	out := map[string]warmBackendView{}
	d.warm.mu.Lock()
	defer d.warm.mu.Unlock()
	for _, name := range d.cfg.BackendNames() {
		bcfg := d.cfg.Backends[name]
		st := d.warm.backends[name]
		if len(bcfg.Warm) == 0 || st == nil {
			continue
		}
		view := warmBackendView{Unsupported: st.Unsupported}
		for _, model := range bcfg.Warm {
			ms := st.Models[model]
			mv := warmModelView{Model: model}
			if ms != nil {
				mv.Resident = ms.Resident
				mv.LastAsserted = ms.LastAsserted
				mv.LastError = ms.LastError
			}
			view.Models = append(view.Models, mv)
		}
		out[name] = view
	}
	return out
}
