package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Auto routing (SPEC.md section 26). The auto policy scores every
// backend for a request from the facts gondola can observe. In
// shadow mode (the current mode does not declare the policy) it
// records what it WOULD have chosen, with its reasons, and never
// steers: the routed Decision always comes from Config.Resolve
// exactly as before, and shadow evaluation runs after that
// decision, off the response path. Since 26.10 the policy also
// steers, live, when the CURRENT mode declares `policy: auto`:
// the same scorer, evaluated on the request path before routing,
// picks the backend (liveAutoDecision), and the mode's default
// backend is the anti-flap incumbent it must beat.
//
// The scorer is a pure function of (config, policy, request, signals)
// so the whole decision table is unit-testable without a network.
// Signals are only facts gondola can observe itself (section 26.3):
// reachability, model residency from /api/ps, gondola's own in-flight
// counts, the section 20 throughput averages, and engine-group
// residency from section 25.

// autoRequest is what the scorer knows about one request.
type autoRequest struct {
	Requested       string // model as requested ("" = model-less)
	Role            string // role name when Requested is a role, else ""
	ActualBackend   string // the backend Resolve actually chose
	ActualServed    string // the model Resolve actually served
	HeaderPin       bool   // an X-Backend header pinned the route
	EstInputTokens  int
	EstOutputTokens int            // the request's explicit output cap, 0 when absent (section 26.11a: a ceiling, never the estimate)
	OutputPrior     map[string]int // measured output prior (section 26.11a) per backend+model, keyed by priorKey; a missing entry is no trusted history
}

// backendSignals is the observable state of one backend at scoring
// time. Resident maps a loaded model name to its VRAM footprint in
// bytes (0 when the size is unknown, e.g. an openai backend).
type backendSignals struct {
	Up       bool
	Resident map[string]int64
	InFlight int
	TPS      map[string]float64 // served model -> measured avg tok/s (section 20)
	// GroupResident is the resident backend of this backend's engine
	// group ("" = ungrouped, or residency unknown).
	GroupResident string
	// FailurePenaltySec is the decayed penalty from recent routing
	// failures (connection failures / proxy 5xx). Added to expected
	// time so recently-unhealthy backends are steered around.
	FailurePenaltySec float64
	RecentFailures    int
}

// autoCandidate is one backend's scored (or excluded) candidacy.
type autoCandidate struct {
	Backend    string
	Model      string // the model this backend would serve
	Excluded   string // exclusion reason; empty when scored
	Resident   bool
	QueueSec   float64
	ColdSec    float64 // cold-load penalty, or the swap penalty for a non-resident grouped backend
	WakeSec    float64
	GenSec     float64
	FailureSec float64 // decayed penalty for recent routing failures
	Failures   int     // recent failure count contributing to FailureSec
	Expected   float64 // QueueSec + ColdSec + WakeSec + GenSec + FailureSec
	TPS        float64 // the tok/s the generation estimate used
}

// autoDecision is the scorer's verdict.
type autoDecision struct {
	Backend        string // would-be winner ("" when NoCandidate)
	Model          string
	Candidates     []autoCandidate
	ActualExpected float64 // expected time of the incumbent candidate; -1 when it was not scored
	HasActual      bool
	NoCandidate    bool
	// KeepActual marks the verdicts that deliberately decline to
	// choose: an explicit pin, and an explicit model no backend has
	// observable evidence for. Live steering treats both (and
	// NoCandidate) as "take the normal Resolve route".
	KeepActual bool
	AntiFlap   bool // the raw winner lost to the incumbent under the min-saving margin
	TopFactor  string
}

// tierTPS is the generation-rate prior for a backend tier, used only
// when no throughput has been measured for that backend+model yet:
// the capability prior (light roles lean to the light tier because
// its models are resident there, heavy work leans to the heavy tier
// because it generates faster there).
func tierTPS(tier string) float64 {
	switch tier {
	case "heavy":
		return 50
	case "light":
		return 25
	default:
		return 30
	}
}

// observedModelBytes returns the largest VRAM footprint any backend
// reports for the model, or 0 when none does.
func observedModelBytes(model string, sig map[string]backendSignals) int64 {
	var best int64
	for _, s := range sig {
		if sz, ok := s.Resident[model]; ok && sz > best {
			best = sz
		}
	}
	return best
}

// canServeExplicit reports the observable evidence that a backend can
// serve an explicitly named model: it is the backend's default, one
// of its family pins matches, a role override names it for this
// backend, or it is resident there. This is evidence for scoring
// only — pass-through routing never consults it.
func (c *Config) canServeExplicit(name, model string, s backendSignals) bool {
	b := c.Backends[name]
	if model == b.DefaultModel {
		return true
	}
	for _, p := range b.ModelPrefixes {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	for _, target := range c.Roles {
		if target.Model(name) == model && len(target.Overrides) > 0 {
			if _, ok := target.Overrides[name]; ok {
				return true
			}
		}
	}
	_, resident := s.Resident[model]
	return resident
}

// candidateModels is the model each backend would serve for one
// request: the role's per-backend model, the explicit model
// untouched (pass-through), or each backend's default.
func (c *Config) candidateModels(requested, role string) map[string]string {
	explicit := requested != "" && role == ""
	models := map[string]string{}
	for _, name := range c.BackendNames() {
		switch {
		case role != "":
			models[name] = c.Roles[role].Model(name)
		case explicit:
			models[name] = requested
		default:
			models[name] = c.Backends[name].DefaultModel
		}
	}
	return models
}

// sharedOutputPrior is the largest trusted p90 among the
// backend+model pairs that could serve one request.
func sharedOutputPrior(models map[string]string, priors map[string]int) int {
	common := 0
	for name, model := range models {
		if prior := priors[priorKey(name, model)]; prior > common {
			common = prior
		}
	}
	return common
}

// evaluateAuto scores every backend for req under policy and returns
// the would-be decision. It never mutates anything.
func (c *Config) evaluateAuto(policy AutoCfg, req autoRequest, sig map[string]backendSignals) autoDecision {
	dec := autoDecision{ActualExpected: -1}
	if req.HeaderPin {
		// An explicit pin is an order (section 26.2): the policy
		// records agreement and scores nothing.
		dec.Backend, dec.Model = req.ActualBackend, req.ActualServed
		dec.KeepActual = true
		dec.TopFactor = "explicit X-Backend pin — the policy does not second-guess a pin"
		return dec
	}
	// Section 26.11a: the request's explicit cap is only a ceiling;
	// the expected output per candidate comes from the measured
	// prior (estOutputTokens), falling back to the cap or the
	// 512-token default when no prior is trusted for the pair.
	estOutCap := req.EstOutputTokens

	// For an explicit model, candidacy needs observable evidence the
	// backend can serve it. When no backend has any, shadow keeps
	// the actual route rather than inventing an inventory.
	explicit := req.Requested != "" && req.Role == ""
	anyEvidence := false
	if explicit {
		for _, name := range c.BackendNames() {
			if c.canServeExplicit(name, req.Requested, sig[name]) {
				anyEvidence = true
				break
			}
		}
		if !anyEvidence {
			dec.Backend, dec.Model = req.ActualBackend, req.ActualServed
			dec.KeepActual = true
			dec.TopFactor = "no backend has observable evidence of the explicit model — keeping the actual route (pass-through)"
			return dec
		}
	}

	// One request has one expected output size. Backend+model
	// histories are selection-biased (a backend that historically
	// received short turns must not appear to generate this request
	// in fewer tokens), so candidates share the largest trusted
	// p90 among the pairs that could serve it. Rates remain
	// backend+model specific; token count does not.
	models := c.candidateModels(req.Requested, req.Role)
	commonPrior := sharedOutputPrior(models, req.OutputPrior)

	for _, name := range c.BackendNames() {
		b := c.Backends[name]
		s := sig[name]
		cand := autoCandidate{Backend: name, Model: models[name]}

		if explicit && !c.canServeExplicit(name, req.Requested, s) {
			cand.Excluded = "no observable evidence it serves the explicit model"
			dec.Candidates = append(dec.Candidates, cand)
			continue
		}

		// Engine groups (section 25): a grouped backend whose engine
		// is not the group's resident cannot have the model resident;
		// choosing it costs a swap. Its queue includes its group
		// peers' in-flight requests — they share one GPU.
		groupPeers := 0
		swap := false
		if b.Group != "" {
			for _, other := range c.BackendNames() {
				if other != name && c.Backends[other].Group == b.Group {
					groupPeers += sig[other].InFlight
				}
			}
			if s.GroupResident != "" && s.GroupResident != name {
				swap = true
			}
		}

		// Residency: the served model loaded on this backend. A
		// non-resident grouped backend reports down (it is stopped),
		// which is a swap, not a wake.
		_, resident := s.Resident[cand.Model]
		cand.Resident = resident && !swap

		// Fit ceiling (section 26.5): a model whose observed
		// footprint exceeds the backend's configured VRAM is not a
		// candidate, unless the policy allows spill. The footprint
		// is the size_vram a backend actually reported for the
		// model — the only VRAM need gondola can observe. With no
		// observation there is no exclusion: gondola does not guess
		// a model's size from its name.
		if b.VRAMGB > 0 && !policy.AllowSpill {
			size := observedModelBytes(cand.Model, sig)
			if size > int64(b.VRAMGB)*(1<<30) {
				cand.Excluded = fmt.Sprintf("model needs ~%.1f GiB, backend vram_gb=%d (fit ceiling)", float64(size)/(1<<30), b.VRAMGB)
				dec.Candidates = append(dec.Candidates, cand)
				continue
			}
		}

		// Wake guardrail: a down backend is a candidate only when
		// this request's role may wake it and it has a MAC. Light
		// roles are not in wake_for_roles by default, so they never
		// wake the big machine (the phase-1 game veto).
		if !s.Up && !swap {
			if b.MAC == "" {
				cand.Excluded = "backend down and has no MAC to wake it"
				dec.Candidates = append(dec.Candidates, cand)
				continue
			}
			if !policy.canWake(req.Role) {
				cand.Excluded = fmt.Sprintf("backend down and role %q may not wake it", roleOrNone(req.Role))
				dec.Candidates = append(dec.Candidates, cand)
				continue
			}
			cand.WakeSec = policy.WakePenaltySec
		}

		// Scoring (section 26.4): expected time is queue wait +
		// cold-load (or swap) penalty + wake penalty + estimated
		// generation time at the measured (or prior) rate, plus a
		// decayed penalty for recent routing failures.
		tps := tierTPS(b.Tier)
		if measured, ok := s.TPS[cand.Model]; ok && measured > 0 {
			tps = measured
		}
		cand.TPS = tps
		candOut := estOutputTokens(estOutCap, commonPrior)
		cand.GenSec = float64(candOut) / tps
		cand.QueueSec = float64(s.InFlight+groupPeers) * cand.GenSec
		switch {
		case cand.Resident:
			cand.ColdSec = 0
		case swap:
			cand.ColdSec = policy.SwapPenaltySec
		default:
			cand.ColdSec = policy.ColdLoadPenaltySec
		}
		cand.FailureSec = s.FailurePenaltySec
		cand.Failures = s.RecentFailures
		cand.Expected = cand.QueueSec + cand.ColdSec + cand.WakeSec + cand.GenSec + cand.FailureSec
		dec.Candidates = append(dec.Candidates, cand)
	}

	// Winner: lowest expected time among scored candidates.
	best := -1
	for i := range dec.Candidates {
		cand := &dec.Candidates[i]
		if cand.Backend == req.ActualBackend && cand.Excluded == "" {
			dec.ActualExpected, dec.HasActual = cand.Expected, true
		}
		if cand.Excluded != "" {
			continue
		}
		if best < 0 || cand.Expected < dec.Candidates[best].Expected {
			best = i
		}
	}
	if best < 0 {
		dec.NoCandidate = true
		dec.TopFactor = "no eligible candidate — auto would fail loudly, no substitution"
		return dec
	}
	winner := dec.Candidates[best]
	dec.Backend, dec.Model = winner.Backend, winner.Model

	// Anti-flap (section 26.5): the challenger must beat the
	// incumbent by the configured margin, or the incumbent serves.
	// In shadow the incumbent is the actually-routed backend; live
	// (26.10) it is the auto mode's default backend — the caller
	// sets ActualBackend/ActualServed to the incumbent either way.
	if dec.HasActual && winner.Backend != req.ActualBackend {
		margin := dec.ActualExpected * float64(policy.MinSavingPct) / 100
		if winner.Expected > dec.ActualExpected-margin {
			dec.AntiFlap = true
			dec.Backend, dec.Model = req.ActualBackend, req.ActualServed
			dec.TopFactor = fmt.Sprintf("anti-flap: %s beats %s by less than the %d%% margin — keeping the incumbent %s",
				winner.Backend, req.ActualBackend, policy.MinSavingPct, req.ActualBackend)
			return dec
		}
	}
	dec.TopFactor = topFactor(dec, winner, req)
	return dec
}

func roleOrNone(role string) string {
	if role == "" {
		return "(none)"
	}
	return role
}

// topFactor names the dominant reason the winner won, comparing its
// terms against the actually-routed candidate's when there is one.
func topFactor(dec autoDecision, winner autoCandidate, req autoRequest) string {
	if winner.Backend == req.ActualBackend {
		if winner.Resident {
			return fmt.Sprintf("auto agrees with the actual route — model resident on %s, lowest expected time", winner.Backend)
		}
		return fmt.Sprintf("auto agrees with the actual route — %s has the lowest expected time", winner.Backend)
	}
	var actual *autoCandidate
	for i := range dec.Candidates {
		if dec.Candidates[i].Backend == req.ActualBackend && dec.Candidates[i].Excluded == "" {
			actual = &dec.Candidates[i]
			break
		}
	}
	if actual == nil {
		return fmt.Sprintf("%s won — the actual backend %s was not an eligible candidate", winner.Backend, req.ActualBackend)
	}
	type diff struct {
		name string
		d    float64
		text string
	}
	diffs := []diff{
		{"queue", actual.QueueSec - winner.QueueSec,
			fmt.Sprintf("%s busy (in-flight load), %s idle", actual.Backend, winner.Backend)},
		{"cold", actual.ColdSec - winner.ColdSec,
			fmt.Sprintf("model resident on %s, cold on %s", winner.Backend, actual.Backend)},
		{"wake", actual.WakeSec - winner.WakeSec,
			fmt.Sprintf("%s is awake, %s would need a wake", winner.Backend, actual.Backend)},
		{"gen", actual.GenSec - winner.GenSec,
			fmt.Sprintf("%s generates faster for this model (%.0f vs %.0f tok/s)", winner.Backend, winner.TPS, actual.TPS)},
		{"failure", actual.FailureSec - winner.FailureSec,
			fmt.Sprintf("%s recently failed/unreachable (%d recent), %s healthy", actual.Backend, actual.Failures, winner.Backend)},
	}
	sort.Slice(diffs, func(i, j int) bool { return diffs[i].d > diffs[j].d })
	if diffs[0].d > 0 {
		return fmt.Sprintf("%s won — %s", winner.Backend, diffs[0].text)
	}
	return fmt.Sprintf("%s won on expected time", winner.Backend)
}

// renderCandidates renders every candidate with its score terms
// (or its exclusion reason) for the SHADOW and AUTO log lines.
func renderCandidates(dec autoDecision) string {
	parts := make([]string, 0, len(dec.Candidates))
	for _, cand := range dec.Candidates {
		if cand.Excluded != "" {
			parts = append(parts, fmt.Sprintf("%s:excluded(%s)", cand.Backend, cand.Excluded))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s:%.1fs(queue=%.1f cold=%.1f wake=%.1f gen=%.1f fail=%.1f n=%d)",
			cand.Backend, cand.Expected, cand.QueueSec, cand.ColdSec, cand.WakeSec, cand.GenSec, cand.FailureSec, cand.Failures))
	}
	return strings.Join(parts, " ")
}

// formatShadow renders one decision as the single SHADOW log line
// and, in its second return, the shorter reason stored on the
// activity entry. Both carry the candidates, every score term, the
// would-be winner, and the top factor, so the shadow log is gradable
// against what actually happened (section 26.6).
func formatShadow(modeName string, req autoRequest, dec autoDecision) (line, activity string) {
	actualEst := "n/a"
	if dec.HasActual {
		actualEst = fmt.Sprintf("%.1fs", dec.ActualExpected)
	}
	would := dec.Backend + "/" + dec.Model
	if dec.NoCandidate {
		would = "none"
	}
	change := dec.Backend != "" && dec.Backend != req.ActualBackend
	line = fmt.Sprintf("SHADOW mode=%s model=%s would=%s actual=%s/%s actual_est=%s change=%v factor=%q candidates=[%s]",
		modeName, req.Requested, would, req.ActualBackend, req.ActualServed, actualEst, change, dec.TopFactor, renderCandidates(dec))
	activity = fmt.Sprintf("shadow: would %s — %s", would, dec.TopFactor)
	return line, activity
}

// formatAuto renders one LIVE steering verdict (section 26.10) as
// the single AUTO log line and the activity-entry reason. final is
// the Decision the request actually took; steered says whether the
// policy's choice is what final carries (false when the verdict was
// to keep the normal route — anti-flap incumbent, no evidence, or
// no eligible candidate).
func formatAuto(modeName string, req autoRequest, dec autoDecision, final Decision, steered bool) (line, activity string) {
	factor := dec.TopFactor
	if dec.NoCandidate {
		factor = "no eligible candidate — fell back to the mode's normal route, no substitution"
	}
	line = fmt.Sprintf("AUTO mode=%s model=%s chose=%s/%s steered=%v factor=%q candidates=[%s]",
		modeName, req.Requested, final.Backend, final.ServedModel, steered, factor, renderCandidates(dec))
	if steered {
		activity = fmt.Sprintf("auto: steered to %s/%s — %s", final.Backend, final.ServedModel, factor)
	} else {
		activity = fmt.Sprintf("auto: kept %s/%s — %s", final.Backend, final.ServedModel, factor)
	}
	return line, activity
}

// liveAutoDecision evaluates the current mode's own auto policy for
// one request, for LIVE steering (section 26.10). The anti-flap
// incumbent is the mode's default backend: ActualBackend and
// ActualServed are set to what the default would serve for this
// request, so a challenger must beat the home base by the margin
// or the default serves — a stable home base, no flapping between
// backends on near-ties. The mode's own Wake switch still gates all
// waking: when it is off, the policy's wake list is emptied before
// scoring, so a down backend is simply not a candidate (the policy
// may only narrow the mode's wake permission, never widen it).
func (c *Config) liveAutoDecision(mode ModeCfg, model, role string, estOut int, priors map[string]int, sig map[string]backendSignals) autoDecision {
	policy, _ := mode.autoPolicy()
	if !mode.Wake {
		policy.WakeForRoles = nil
	}
	incumbent := mode.Default
	served := ""
	switch {
	case role != "":
		served = c.Roles[role].Model(incumbent)
	case model != "":
		served = model
	default:
		served = c.Backends[incumbent].DefaultModel
	}
	req := autoRequest{
		Requested: model, Role: role,
		ActualBackend: incumbent, ActualServed: served,
		EstOutputTokens: estOut,
		OutputPrior:     priors,
	}
	return c.evaluateAuto(policy, req, sig)
}

// decisionFromAuto converts a live verdict into the Decision the
// request takes. Verdicts that decline to choose (KeepActual,
// NoCandidate) return the fallback — the normal Resolve outcome —
// untouched, so an explicit model is never substituted and a
// request the policy cannot place fails through the ordinary
// routing path, loudly, exactly as it would have before auto. The
// second return reports whether the returned Decision is the
// policy's choice rather than the fallback kept.
func decisionFromAuto(dec autoDecision, fallback Decision, requested string) (Decision, bool) {
	if dec.KeepActual || dec.NoCandidate || dec.Backend == "" {
		return fallback, false
	}
	d := Decision{Backend: dec.Backend, ServedModel: dec.Model, Rewritten: dec.Model != requested}
	return d, d.Backend != fallback.Backend || d.ServedModel != fallback.ServedModel
}

const defaultEstOutputTokens = 512

// estOutputTokens combines a request's explicit output cap with the
// measured output prior for the backend+model that would serve it
// (section 26.11a). With a trusted prior the cap is only a ceiling:
// estOut = min(cap, prior). With no cap the prior is the estimate.
// With no trusted history the existing behaviour stands: the cap
// when present, else the 512-token fallback.
func estOutputTokens(outCap, prior int) int {
	switch {
	case prior > 0 && outCap > 0:
		return min(prior, outCap)
	case prior > 0:
		return prior
	case outCap > 0:
		return outCap
	default:
		return defaultEstOutputTokens
	}
}

// priorKey is the activity-ring key of one backend+model pair's
// measured output prior.
func priorKey(backend, model string) string {
	return backend + "\x00" + model
}

// estimateRequestTokens estimates a request's input size and reads
// its requested output cap from the raw body. Input is the message /
// prompt text at ~4 bytes per token. The second return is the
// explicit num_predict / max_tokens / max_completion_tokens cap when
// present, else 0: since section 26.11a the cap is only a ceiling —
// the expected output itself comes from the measured prior
// (estOutputTokens). Estimates only — they feed scoring, never
// routing.
func estimateRequestTokens(raw []byte) (input, outCap int) {
	if len(raw) == 0 {
		return 0, 0
	}
	var body struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Prompt  json.RawMessage `json:"prompt"`
		Options struct {
			NumPredict int `json:"num_predict"`
		} `json:"options"`
		MaxTokens         int `json:"max_tokens"`
		MaxCompletionToks int `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return len(raw) / 4, 0
	}
	textBytes := 0
	for _, m := range body.Messages {
		if t := messageText(m.Content); t != "" {
			textBytes += len(t)
		} else {
			textBytes += len(m.Content)
		}
	}
	if len(body.Prompt) > 0 {
		var p string
		if err := json.Unmarshal(body.Prompt, &p); err == nil {
			textBytes += len(p)
		}
	}
	input = textBytes / 4
	switch {
	case body.Options.NumPredict > 0:
		outCap = body.Options.NumPredict
	case body.MaxTokens > 0:
		outCap = body.MaxTokens
	case body.MaxCompletionToks > 0:
		outCap = body.MaxCompletionToks
	}
	return input, outCap
}

// outputPriors computes the measured output prior (section 26.11a)
// from activity-ring entries, newest first: per backend+model, the
// eval_count of completed responses only (eval_count > 0 — errored
// or cancelled responses carry none and never enter the prior),
// windowed to the last `samples` such responses, trusted only once
// there are at least `minSamples` of them. The prior is the window's
// p90 (nearest rank); untrusted pairs are absent from the result.
func outputPriors(entries []activityEntry, samples, minSamples int) map[string]int {
	if samples <= 0 {
		samples = defaultOutputPriorSamples
	}
	if minSamples <= 0 {
		minSamples = defaultOutputPriorMinSamples
	}
	windows := map[string][]int{}
	for _, e := range entries {
		if e.Kind != "response" || e.EvalCount <= 0 {
			continue
		}
		k := priorKey(e.Backend, e.Served)
		if w := windows[k]; len(w) < samples {
			windows[k] = append(w, e.EvalCount)
		}
	}
	out := map[string]int{}
	for k, w := range windows {
		if len(w) < minSamples {
			continue
		}
		sort.Ints(w)
		// Nearest-rank p90: the ceil(0.9*n)-th smallest value.
		out[k] = w[(len(w)*9+9)/10-1]
	}
	return out
}

// --- runtime wiring: in-flight counts and signal snapshots ---

// inflightCounter tracks gondola's own routed-but-unfinished
// requests per backend (section 26.3). Section 30.1 admission
// accounting extends it with a per-backend token sum beside the
// count: the sum of the admitted requests' estimated sizes. The
// section 26.4 QueueSec term still reads counts only; the token
// sum is admission's alone.
type inflightCounter struct {
	mu      sync.Mutex
	counts  map[string]int
	pending map[string]int // routed/reserved, including admission-queued
	tokens  map[string]int
}

func newInflightCounter() *inflightCounter {
	return &inflightCounter{counts: map[string]int{}, pending: map[string]int{}, tokens: map[string]int{}}
}

func (c *inflightCounter) inc(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counts[name]++
}

func (c *inflightCounter) dec(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts[name] > 0 {
		c.counts[name]--
	}
}

func (c *inflightCounter) reserve(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending[name]++
}

func (c *inflightCounter) unreserve(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending[name] > 0 {
		c.pending[name]--
	}
}

// admitReserved converts a routing reservation into admitted
// in-flight work without a gap another decision could miss.
func (c *inflightCounter) admitReserved(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending[name] > 0 {
		c.pending[name]--
	}
	c.counts[name]++
}

func (c *inflightCounter) get(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[name] + c.pending[name]
}

// charge adds an admitted request's estimated size to the
// backend's in-flight token sum (section 30.1).
func (c *inflightCounter) charge(name string, tokens int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens[name] += tokens
}

// uncharge removes a completed request's admitted estimate from
// the sum. The release is exact — the admitted estimate is
// subtracted, whatever the response actually measured (section
// 30.1: admission never retcons).
func (c *inflightCounter) uncharge(name string, tokens int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens[name] -= tokens
	if c.tokens[name] < 0 {
		c.tokens[name] = 0
	}
}

// charged returns the backend's in-flight token sum.
func (c *inflightCounter) charged(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokens[name]
}

// signalCacheTTL bounds how stale a shadow signal snapshot may be;
// it also bounds the probe cost shadow adds to the fleet (probes run
// in a shadow goroutine, never on the response path).
const signalCacheTTL = 10 * time.Second

type signalCache struct {
	mu  sync.Mutex
	at  time.Time
	sig map[string]backendSignals
}

// failureTracker records recent per-backend routing failures so the
// auto scorer can penalize unhealthy backends. Only gondola-observed
// forwarding failures are recorded (unreachable/connect failure and
// upstream 5xx responses). It is safe for concurrent use.
type failureTracker struct {
	mu     sync.Mutex
	events map[string][]time.Time
	// serviceDown records the last time a backend answered with an
	// upstream error (5xx): the machine is up, only the service is
	// unhealthy. The wake path reads it to skip useless magic
	// packets (SPEC.md section 32.2).
	serviceDown map[string]time.Time
}

func newFailureTracker() *failureTracker {
	return &failureTracker{events: map[string][]time.Time{}, serviceDown: map[string]time.Time{}}
}

// recordServiceDown marks backend as answering-but-unhealthy at at.
func (f *failureTracker) recordServiceDown(backend string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.serviceDown[backend] = at
}

// serviceDownWithin reports whether backend has a service-down
// observation younger than window.
func (f *failureTracker) serviceDownWithin(backend string, now time.Time, window time.Duration) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	at, ok := f.serviceDown[backend]
	if !ok {
		return false
	}
	if now.Sub(at) >= window {
		delete(f.serviceDown, backend)
		return false
	}
	return true
}

func (f *failureTracker) record(backend string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events[backend] = append(f.events[backend], at)
}

// penalty returns the decayed failure penalty and the contributing
// failure count for backend over window. Each failure contributes
// failurePenalty * (remaining/window), so penalties decay linearly
// and a recovered backend is readmitted as events age out.
func (f *failureTracker) penalty(backend string, now time.Time, window, failurePenalty float64) (float64, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ev := f.events[backend]
	if len(ev) == 0 || window <= 0 || failurePenalty <= 0 {
		return 0, 0
	}
	kept := ev[:0]
	var sum float64
	for _, t := range ev {
		age := now.Sub(t)
		if age < 0 || age >= time.Duration(window*float64(time.Second)) {
			continue
		}
		kept = append(kept, t)
		rem := 1 - (age.Seconds() / window)
		if rem > 0 {
			sum += failurePenalty * rem
		}
	}
	if len(kept) == 0 {
		delete(f.events, backend)
	} else {
		f.events[backend] = append([]time.Time(nil), kept...)
	}
	return sum, len(kept)
}

// snapshotSignals returns a cached-or-fresh snapshot of every
// backend's observable state. Probes use short timeouts and run in
// parallel. A backend that does not answer is simply down.
func (d *Dispatcher) snapshotSignals() map[string]backendSignals {
	d.sigCache.mu.Lock()
	defer d.sigCache.mu.Unlock()
	if d.sigCache.sig != nil && time.Since(d.sigCache.at) < signalCacheTTL {
		// Probe facts may be cached; Gondola's own queue may not.
		out := make(map[string]backendSignals, len(d.sigCache.sig))
		for name, s := range d.sigCache.sig {
			s.InFlight = d.inflight.get(name)
			out[name] = s
		}
		return out
	}
	probe := &http.Client{Timeout: 2 * time.Second}
	out := map[string]backendSignals{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, name := range d.cfg.BackendNames() {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			b := d.cfg.Backends[name]
			s := backendSignals{Resident: map[string]int64{}, TPS: map[string]float64{}}
			s.Up = reachable(probe, b)
			if s.Up && !b.IsOpenAI() {
				s.Resident = fetchResident(probe, b)
			}
			if b.Group != "" {
				if g, ok := d.groups[b.Group]; ok {
					g.stateMu.Lock()
					s.GroupResident = g.resident
					g.stateMu.Unlock()
				}
				// An openai grouped backend serves exactly its
				// default model, and only while it is the group's
				// resident engine.
				if b.IsOpenAI() && s.GroupResident == name {
					s.Resident[b.DefaultModel] = 0
				}
			}
			s.InFlight = d.inflight.get(name)
			mu.Lock()
			out[name] = s
			mu.Unlock()
		}(name)
	}
	wg.Wait()
	// Measured throughput (section 20) from the activity ring.
	summary := throughputSummary(d.activity.recent(activityCapacity))
	if rows, ok := summary["by_backend_model"].([]map[string]any); ok {
		for _, row := range rows {
			backend, _ := row["backend"].(string)
			model, _ := row["model"].(string)
			tps, _ := row["avg_tok_per_sec"].(float64)
			if s, ok := out[backend]; ok && tps > 0 {
				s.TPS[model] = tps
			}
		}
	}
	d.sigCache.at = time.Now()
	d.sigCache.sig = out
	return out
}

// outputPriors returns the measured output prior (section 26.11a)
// for every backend+model pair with trusted history, computed from
// the activity ring under the policy's window and trust threshold.
func (d *Dispatcher) outputPriors(policy AutoCfg) map[string]int {
	return outputPriors(d.activity.recent(activityCapacity), policy.OutputPriorSamples, policy.OutputPriorMinSamples)
}

func (d *Dispatcher) noteBackendFailure(backend string) {
	if d == nil || d.failures == nil || backend == "" {
		return
	}
	d.failures.record(backend, time.Now())
}

// noteBackendServiceDown records that backend answered its proxy
// request with an upstream error: the machine is up and only the
// service is unhealthy (SPEC.md section 32.2).
func (d *Dispatcher) noteBackendServiceDown(backend string) {
	if d == nil || d.failures == nil || backend == "" {
		return
	}
	d.failures.recordServiceDown(backend, time.Now())
}

func (d *Dispatcher) applyFailurePenalties(sigs map[string]backendSignals, policy AutoCfg) map[string]backendSignals {
	if d == nil || d.failures == nil {
		return sigs
	}
	window := policy.FailureWindowSec
	pen := policy.FailurePenaltySec
	if window <= 0 || pen <= 0 {
		return sigs
	}
	now := time.Now()
	out := make(map[string]backendSignals, len(sigs))
	for name, s := range sigs {
		p, n := d.failures.penalty(name, now, window, pen)
		s.FailurePenaltySec = p
		s.RecentFailures = n
		out[name] = s
	}
	return out
}

// residencyCredit reports the openai-dialect backends credited with
// residency (section 26.11b), keyed by backend name: the backend's
// most recent completed response entry in the ring served its
// configured default model within bound. Entries arrive newest
// first, so the first response entry seen for a backend is its most
// recent one; anything else — an older default-model response, a
// different model, no entry — earns no credit.
func residencyCredit(entries []activityEntry, cfg *Config, bound time.Duration) map[string]bool {
	decided := map[string]bool{}
	credit := map[string]bool{}
	now := time.Now()
	for _, e := range entries {
		if e.Kind != "response" || decided[e.Backend] {
			continue
		}
		decided[e.Backend] = true
		b, ok := cfg.Backends[e.Backend]
		if !ok || !b.IsOpenAI() || b.DefaultModel == "" {
			continue
		}
		if e.Served == b.DefaultModel && now.Sub(e.Time) <= bound {
			credit[e.Backend] = true
		}
	}
	return credit
}

// withResidencyCredit applies the section 26.11b residency credit to
// a signal snapshot: an openai-dialect backend that is up, and whose
// most recent completed response in the activity ring served its
// configured default model within the policy's window, is credited
// with that model resident — the cold-load penalty does not apply to
// it. The snapshot itself is never mutated; credited backends are
// copied.
func (d *Dispatcher) withResidencyCredit(sigs map[string]backendSignals, policy AutoCfg) map[string]backendSignals {
	credit := residencyCredit(d.activity.recent(activityCapacity), d.cfg, time.Duration(policy.ResidencyCreditMinutes)*time.Minute)
	if len(credit) == 0 {
		return sigs
	}
	out := make(map[string]backendSignals, len(sigs))
	for name, s := range sigs {
		if s.Up && credit[name] {
			model := d.cfg.Backends[name].DefaultModel
			res := make(map[string]int64, len(s.Resident)+1)
			for k, v := range s.Resident {
				res[k] = v
			}
			res[model] = 0
			s.Resident = res
		}
		out[name] = s
	}
	return out
}

// fetchResident reads a backend's /api/ps: the models it currently
// holds, with their VRAM footprints.
func fetchResident(client *http.Client, b BackendCfg) map[string]int64 {
	out := map[string]int64{}
	resp, err := client.Get(strings.TrimRight(b.URL, "/") + "/api/ps")
	if err != nil {
		return out
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out
	}
	var body struct {
		Models []struct {
			Name     string `json:"name"`
			SizeVRAM int64  `json:"size_vram"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return out
	}
	for _, m := range body.Models {
		out[m.Name] = m.SizeVRAM
	}
	return out
}

// shadowLog evaluates the auto policy for one routed request and
// records the verdict: a SHADOW line on stdout and the reason on the
// request's activity entry. It runs in its own goroutine, after the
// real decision, and can neither delay nor alter the route. When no
// mode declares `policy: auto`, it does nothing at all.
func (d *Dispatcher) shadowLog(entryID uint64, modeName string, req autoRequest) {
	policy, ok := d.cfg.AutoPolicy()
	if !ok {
		return
	}
	req.OutputPrior = d.outputPriors(policy)
	go func() {
		sigs := d.withResidencyCredit(d.snapshotSignals(), policy)
		sigs = d.applyFailurePenalties(sigs, policy)
		start := time.Now()
		dec := d.cfg.evaluateAuto(policy, req, sigs)
		latency := time.Since(start)
		agreed := !(dec.Backend != "" && dec.Backend != req.ActualBackend)
		d.metrics.record(decisionRecord{
			Mode: modeName, Requested: req.Requested,
			Backend: dec.Backend, Model: dec.Model,
			Agreed: agreed, Steered: !agreed,
			FailureSec: chosenFailureSec(dec), Latency: latency,
			Candidates: dec.Candidates, NoCandidate: dec.NoCandidate,
			KeepActual: dec.KeepActual,
		})
		line, activity := formatShadow(modeName, req, dec)
		d.logf("%s", line)
		if entryID != 0 {
			d.activity.setShadow(entryID, activity)
		}
	}()
}
