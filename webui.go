package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The web UI (SPEC.md section 15): one embedded page at /ui backed by
// /admin/* JSON endpoints. The page shell is served openly like /health;
// every data endpoint follows the section 10 admin rule — open when no
// admin token is configured, Bearer-token-gated when one is.

//go:embed ui.html
var uiPage []byte

const activityCapacity = 300

// activityEntry is one recorded routing or admin event.
type activityEntry struct {
	id              uint64
	Time            time.Time `json:"time"`
	Kind            string    `json:"kind"` // "route", "response", "mode", "config", "wake", "warm", "release"
	Mode            string    `json:"mode,omitempty"`
	Requested       string    `json:"requested,omitempty"`
	Served          string    `json:"served,omitempty"`
	Backend         string    `json:"backend,omitempty"`
	Path            string    `json:"path,omitempty"`
	Status          int       `json:"status,omitempty"`
	Rewritten       bool      `json:"rewritten,omitempty"`
	Ms              int64     `json:"ms,omitempty"`
	Detail          string    `json:"detail,omitempty"`
	Shadow          string    `json:"shadow,omitempty"` // auto-routing shadow verdict (section 26)
	Input           string    `json:"input,omitempty"`
	EvalCount       int       `json:"eval_count,omitempty"`
	PromptEvalCount int       `json:"prompt_eval_count,omitempty"`
	TPS             float64   `json:"tok_per_sec,omitempty"`
	TPSApprox       bool      `json:"tok_per_sec_approx,omitempty"`
	Chunks          int       `json:"chunks,omitempty"` // proxy write chunks (response entries, section 27.9)
}

// activityLog is a fixed-capacity ring of recent events, newest last.
// In-memory by design: it is a live view, not an audit trail, and it
// resets when the process restarts.
type activityLog struct {
	mu      sync.Mutex
	seq     uint64
	entries []activityEntry
}

func newActivityLog() *activityLog { return &activityLog{} }

func (a *activityLog) add(e activityEntry) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	a.seq++
	e.id = a.seq
	a.entries = append(a.entries, e)
	if len(a.entries) > activityCapacity {
		a.entries = a.entries[len(a.entries)-activityCapacity:]
	}
	return e.id
}

// complete finalizes a route entry once its stream ends: the true
// total duration replaces the time-to-headers recorded at add time,
// and the observed throughput counters land (section 20).
func (a *activityLog) complete(id uint64, totalMs int64, tp throughput) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.entries {
		if a.entries[i].id == id {
			a.entries[i].Ms = totalMs
			a.entries[i].EvalCount = tp.evalCount
			a.entries[i].PromptEvalCount = tp.promptEvalCount
			a.entries[i].TPS = tp.tps
			a.entries[i].TPSApprox = tp.approx
			return
		}
	}
}

// markAborted rewrites a route entry as a section 31.2 abort:
// status 499, the abort Detail, and Ms set to the admission-to-
// abort span the admission controller recorded. No response
// entry is ever paired with an aborted route entry — there was
// no response — so the aborted generation's partial token count
// never enters the section 26.11a output priors.
func (a *activityLog) markAborted(id uint64, ms int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.entries {
		if a.entries[i].id == id {
			a.entries[i].Status = statusClientClosedRequest
			a.entries[i].Detail = "aborted for interactive priority"
			a.entries[i].Ms = ms
			return
		}
	}
}

// addResponse records the response-completion entry (section
// 27.9): the receipt that closes the loop the route entry opens.
// It is added after the response has finished streaming back, off
// the delivery path, and carries the same backend/model/status as
// its route entry plus the measured outcome — total elapsed time
// and the observed token counters, or the chunk count when the
// backend reported no usage.
func (a *activityLog) addResponse(route activityEntry, totalMs int64, tp throughput, chunks int) uint64 {
	// A Detail already on the route entry wins over the computed
	// completion summary: it is the section 30.4 cancellation
	// label, set by the proxy when the stream ended because the
	// client left.
	detail := route.Detail
	if detail == "" {
		detail = responseDetail(tp, chunks)
	}
	e := activityEntry{
		Kind: "response", Mode: route.Mode, Requested: route.Requested,
		Served: route.Served, Backend: route.Backend, Path: route.Path,
		Status: route.Status, Rewritten: route.Rewritten, Ms: totalMs,
		EvalCount: tp.evalCount, PromptEvalCount: tp.promptEvalCount,
		TPS: tp.tps, TPSApprox: tp.approx, Chunks: chunks,
		Detail: detail,
	}
	return a.add(e)
}

// responseDetail renders the completion entry's one-line summary:
// token counts when the backend reported usage, otherwise the
// number of chunks the response arrived in.
func responseDetail(tp throughput, chunks int) string {
	switch {
	case tp.evalCount > 0:
		return fmt.Sprintf("response complete: %d tokens (%d prompt)", tp.evalCount, tp.promptEvalCount)
	case chunks > 0:
		return fmt.Sprintf("response complete: %d chunks (no usage reported)", chunks)
	default:
		return "response complete"
	}
}

// setShadow attaches a shadow verdict (section 26) to an entry.
// Shadow evaluation runs off the response path, after the route was
// recorded, so the verdict lands on the entry asynchronously.
func (a *activityLog) setShadow(id uint64, text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.entries {
		if a.entries[i].id == id {
			a.entries[i].Shadow = text
			return
		}
	}
}

// recent returns up to n entries, newest first.
func (a *activityLog) recent(n int) []activityEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []activityEntry{}
	for i := len(a.entries) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, a.entries[i])
	}
	return out
}

// requireAdmin enforces the section 10 admin rule. It returns false
// (and writes the 401) when a token is configured and not presented.
func (d *Dispatcher) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	token := d.cfg.Server.AdminToken
	if token == "" {
		return true
	}
	if r.Header.Get("Authorization") == "Bearer "+token {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "admin token required"})
	return false
}

func (d *Dispatcher) handleUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(uiPage)
}

func (d *Dispatcher) handleActivity(w http.ResponseWriter, r *http.Request) {
	if !d.requireAdmin(w, r) {
		return
	}
	entries := d.activity.recent(200)
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "throughput": throughputSummary(entries)})
}

// The admin token is the one secret a config file can hold. The editor
// never receives it: GET replaces its value with a placeholder, and
// PUT substitutes the real value back when the placeholder survives,
// so a load-edit-save round trip cannot leak or clobber it. Typing a
// new value in its place rotates the token (effective on restart).
const redactedToken = "__REDACTED__"

var adminTokenLine = regexp.MustCompile(`(?m)^(\s*admin_token:\s*).*$`)

func redactToken(text string) string {
	return adminTokenLine.ReplaceAllString(text, "${1}"+redactedToken)
}

func (d *Dispatcher) handleConfigGet(w http.ResponseWriter, r *http.Request) {
	if !d.requireAdmin(w, r) {
		return
	}
	if d.cfgPath == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "config path unknown"})
		return
	}
	raw, err := os.ReadFile(d.cfgPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": d.cfgPath, "yaml": redactToken(string(raw))})
}

// writeConfigFile replaces the config file's contents. It prefers an
// atomic temp-file-plus-rename; when the config is a single-file bind
// mount (a common Docker shape) renaming over it is impossible
// (EBUSY), so it falls back to writing in place. The content has
// already been validated at this point, and the caller's .bak copy is
// the recovery path.
func writeConfigFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err == nil {
		return nil
	}
	defer os.Remove(tmp)
	return os.WriteFile(path, data, 0o644)
}

func (d *Dispatcher) handleConfigPut(w http.ResponseWriter, r *http.Request) {
	if !d.requireAdmin(w, r) {
		return
	}
	if d.cfgPath == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "config path unknown"})
		return
	}
	var body struct {
		YAML string `json:"yaml"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "body must be {\"yaml\": \"<config text>\"}"})
		return
	}
	text := body.YAML
	if strings.Contains(text, redactedToken) {
		text = adminTokenLine.ReplaceAllString(text, "${1}"+d.cfg.Server.AdminToken)
	}
	// Validate through the real loader path: an invalid config is
	// rejected here and never reaches the disk.
	if _, err := parseConfig([]byte(text)); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if prev, err := os.ReadFile(d.cfgPath); err == nil {
		_ = os.WriteFile(d.cfgPath+".bak", prev, 0o644)
	}
	if err := writeConfigFile(d.cfgPath, []byte(text)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	d.logf("CONFIG saved via web UI (restart to apply)")
	d.activity.add(activityEntry{Kind: "config", Detail: "config saved via web UI; restart to apply"})
	writeJSON(w, http.StatusOK, map[string]any{"saved": true, "restart_required": true})
}
