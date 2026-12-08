package main

import "encoding/json"

// Background output bounds (SPEC section 31.1, stage A: the
// clamp; stage B adds the preempt-by-abort backstop beside it).
//
// A request whose resolved section 30.2 class is background has
// its output cap rewritten before proxying: the effective cap is
// the per-role override when the operator's table names the
// request's role, else the global background cap (default 2048).
// A client cap above the effective cap is lowered to it; no cap
// at all has the cap inserted; a cap at or below stands untouched
// — the clamp is a ceiling, never a floor. Interactive and normal
// requests are never clamped: there is one class resolution
// (requestPriorityClass) and the clamp, the queue, and the
// registry all read the same answer — class is class.
//
// The clamp modifies a request parameter, never the model
// (section 31.3): the model named is the model served, the
// backend chosen is the backend routed, the prompt bytes are
// untouched, and every rewrite is logged (server.go) and marked
// in the in-flight registry (now.go).

// isGenerationPath reports whether path carries a generation the
// clamp can bound. Embeddings, /api/show, /api/ps and every other
// proxied path have no generation and are never clamped.
func isGenerationPath(path string) bool {
	switch path {
	case "/v1/chat/completions", "/api/chat", "/api/generate":
		return true
	}
	return false
}

// clampOutcome describes one clamp decision: whether a rewrite
// fired, the effective cap applied, and the cap the client sent
// (0 = the client sent none; the cap was inserted). clientCap
// follows estimateRequestTokens' precedence across the cap
// fields, so the log line prices the request the way the
// estimator did before the rewrite.
type clampOutcome struct {
	fired     bool
	cap       int
	clientCap int
}

// capFieldValue reads one integer cap field from a decoded body
// (or its options object). A field counts as sent only when it is
// present and positive — a zero cap is the client's spelling of
// "no cap", the same reading estimateRequestTokens gives it.
func capFieldValue(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	f, ok := m[key].(float64)
	if !ok || f <= 0 {
		return 0, false
	}
	return int(f), true
}

// applyBackgroundClamp rewrites raw's output-cap fields down to
// cap, on a generation path. The fields rewritten are the
// dialect's own: max_tokens (and max_completion_tokens when that
// is the field the client used) on the OpenAI paths,
// options.num_predict on the Ollama paths — the same fields
// estimateRequestTokens reads. When the client sent no cap, the
// path's own field is inserted (options.num_predict for the
// Ollama paths, max_tokens otherwise). When no field exceeds the
// cap, raw is returned byte-identical and the outcome reports no
// fire.
func applyBackgroundClamp(raw []byte, path string, cap int) ([]byte, clampOutcome) {
	if len(raw) == 0 {
		return raw, clampOutcome{}
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return raw, clampOutcome{}
	}
	_, clientCap := estimateRequestTokens(raw)
	opts, _ := body["options"].(map[string]any)
	numPred, hasNumPred := capFieldValue(opts, "num_predict")
	maxTok, hasMaxTok := capFieldValue(body, "max_tokens")
	maxComp, hasMaxComp := capFieldValue(body, "max_completion_tokens")

	out := clampOutcome{cap: cap, clientCap: clientCap}
	switch {
	case !hasNumPred && !hasMaxTok && !hasMaxComp:
		// No cap sent: insert the path dialect's own field.
		if path == "/api/chat" || path == "/api/generate" {
			if opts == nil {
				opts = map[string]any{}
				body["options"] = opts
			}
			opts["num_predict"] = cap
		} else {
			body["max_tokens"] = cap
		}
		out.fired = true
	default:
		// Lower every cap field the client sent above the cap;
		// fields at or below it stand.
		if hasNumPred && numPred > cap {
			opts["num_predict"] = cap
			out.fired = true
		}
		if hasMaxTok && maxTok > cap {
			body["max_tokens"] = cap
			out.fired = true
		}
		if hasMaxComp && maxComp > cap {
			body["max_completion_tokens"] = cap
			out.fired = true
		}
	}
	if !out.fired {
		return raw, clampOutcome{}
	}
	nb, err := json.Marshal(body)
	if err != nil {
		return raw, clampOutcome{}
	}
	return nb, out
}
