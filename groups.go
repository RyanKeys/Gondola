package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Engine groups (SPEC.md section 25): backends that share one GPU,
// at most one resident at a time. Before a request is routed to a
// grouped backend that is not the group's resident, gondola asks
// the group's agent to switch engines and waits for it to report
// ready. A failed switch fails the request loudly — there is no
// silent fallback to the other engine (DESIGN.md invariant 1).
//
// A grouped request holds its group's lock from the ensure step
// through the end of proxying: the resident engine is a single
// physical GPU, and letting another request swap it away
// mid-generation would kill the in-flight request. Inference on
// one GPU is serial in practice, so this costs nothing real.

// swapResult is the most recent ensure outcome for one group.
type swapResult struct {
	To    string    `json:"to"`
	At    time.Time `json:"at"`
	OK    bool      `json:"ok"`
	Noop  bool      `json:"noop,omitempty"`
	Error string    `json:"error,omitempty"`
}

// groupState is one group's runtime state. mu serializes grouped
// requests; stateMu guards the residency fields alone so the
// settings view never blocks behind a long generation.
type groupState struct {
	mu       sync.Mutex
	stateMu  sync.Mutex
	resident string // backend name; "" = unknown
	last     swapResult
}

// groupView is a group's state as exposed in /admin/settings
// (section 25.6).
type groupView struct {
	Resident string     `json:"resident"`
	LastSwap swapResult `json:"last_swap"`
}

func buildGroups(cfg *Config) map[string]*groupState {
	groups := map[string]*groupState{}
	for _, b := range cfg.Backends {
		if b.Group != "" {
			if _, ok := groups[b.Group]; !ok {
				groups[b.Group] = &groupState{}
			}
		}
	}
	return groups
}

func (d *Dispatcher) groupsView() map[string]groupView {
	out := map[string]groupView{}
	for name, g := range d.groups {
		g.stateMu.Lock()
		out[name] = groupView{Resident: g.resident, LastSwap: g.last}
		g.stateMu.Unlock()
	}
	return out
}

// agentClient bounds a swap at 60s (section 25.3). It is separate
// from the proxy client, which deliberately has no timeout.
var agentClient = &http.Client{Timeout: 60 * time.Second}

// lockGroup takes the backend's group lock and returns the unlock
// function, or nil for an ungrouped backend. The proxy holds the
// lock for the whole request (see the package comment above).
func (d *Dispatcher) lockGroup(backend string) func() {
	bcfg := d.cfg.Backends[backend]
	if bcfg.Group == "" {
		return nil
	}
	g := d.groups[bcfg.Group]
	g.mu.Lock()
	return g.mu.Unlock
}

// ensureResident makes backend the resident engine of its group,
// switching via the group agent when it is not already resident.
// The caller must hold the group lock (lockGroup). This runs
// before the reachability probe: a non-resident grouped backend
// is expected to be down until the swap starts it.
func (d *Dispatcher) ensureResident(backend string) error {
	bcfg := d.cfg.Backends[backend]
	if bcfg.Group == "" {
		return nil
	}
	g := d.groups[bcfg.Group]
	g.stateMu.Lock()
	resident := g.resident
	g.stateMu.Unlock()
	if resident == backend {
		return nil
	}
	from := resident
	if from == "" {
		from = "unknown"
	}
	payload, _ := json.Marshal(map[string]string{"to": bcfg.AgentName})
	req, err := http.NewRequest(http.MethodPost,
		strings.TrimRight(bcfg.AgentURL, "/")+"/switch", bytes.NewReader(payload))
	if err != nil {
		return d.swapFailed(g, bcfg.Group, backend, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bcfg.AgentToken != "" {
		req.Header.Set("Authorization", "Bearer "+bcfg.AgentToken)
	}
	resp, err := agentClient.Do(req)
	if err != nil {
		return d.swapFailed(g, bcfg.Group, backend, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return d.swapFailed(g, bcfg.Group, backend,
			fmt.Errorf("agent returned %s", resp.Status))
	}
	var body struct {
		Noop bool `json:"noop"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	g.stateMu.Lock()
	g.resident = backend
	g.last = swapResult{To: backend, At: time.Now(), OK: true, Noop: body.Noop}
	g.stateMu.Unlock()
	if !body.Noop {
		d.logf("SWAP group=%s from=%s to=%s", bcfg.Group, from, backend)
	}
	return nil
}

// swapFailed records a failed ensure, marks residency unknown so
// the next request retries from scratch (section 25.3), logs the
// failure, and returns it for the caller to surface as a 502.
func (d *Dispatcher) swapFailed(g *groupState, group, backend string, err error) error {
	g.stateMu.Lock()
	g.resident = ""
	g.last = swapResult{To: backend, At: time.Now(), OK: false, Error: err.Error()}
	g.stateMu.Unlock()
	d.logf("SWAP-FAIL group=%s to=%s err=%v", group, backend, err)
	return fmt.Errorf("engine swap to backend %q in group %q failed: %w", backend, group, err)
}
