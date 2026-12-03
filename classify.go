package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Model auto-selection (SPEC.md section 27). Section 26 picks the
// machine; this section picks the class — but only for a request
// that named nothing: in a `policy: auto` mode, a request whose
// model is absent, empty, or the literal "auto" is classified into
// one of the existing role classes (utility / brain / coder), and
// the chosen class then feeds the section 26 scorer unchanged.
// A request that names a model or a role is never classified, and
// classification can never override a caller's explicit choice.
//
// Phase 1 is deterministic: signals come from the request body
// alone, no extra model call is made, and every verdict logs a
// CLASSIFY line with the features that decided it. The Phase 2
// classifier assist (27.5) is specced but deliberately not built.

// classRank orders the classes for the X-Min-Class floor (27.4)
// and for context-fit escalation (27.3 rule 3).
func classRank(class string) int {
	switch class {
	case "utility":
		return 0
	case "brain":
		return 1
	case "coder":
		return 2
	}
	return -1
}

var classOrder = []string{"utility", "brain", "coder"}

// normalizeClass validates an X-Min-Class header value. "heavy" is
// accepted as an alias for coder (heavy is retired to coder).
// Anything else is not a class and yields "".
func normalizeClass(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "utility":
		return "utility"
	case "brain":
		return "brain"
	case "coder", "heavy":
		return "coder"
	}
	return ""
}

// classifyInput is everything the classifier may look at: facts
// parsed from the one request body, nothing else.
type classifyInput struct {
	HasTools         bool   // the request carries tool / function definitions (or tool-shaped history)
	ToolText         string // lowercased tool names + descriptions, for code-editing detection
	LatestUser       string // latest user message text (the prompt, for generate-shaped bodies)
	AllText          string // every message's text, concatenated
	NumMessages      int
	EstInputTokens   int // section 26.3 estimator, whole body
	LatestUserTokens int // same estimator, latest user message only
	MaxTokens        int // requested output tokens; 0 when unset
	MinClass         string
}

// parseClassifyInput extracts the classification signals from a raw
// request body. minClass is the raw X-Min-Class header value.
func parseClassifyInput(raw []byte, minClass string) classifyInput {
	in := classifyInput{MinClass: minClass}
	in.EstInputTokens, _ = estimateRequestTokens(raw)
	if len(raw) == 0 {
		return in
	}
	var body struct {
		Messages []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			ToolCalls json.RawMessage `json:"tool_calls"`
		} `json:"messages"`
		Prompt            json.RawMessage   `json:"prompt"`
		Tools             []json.RawMessage `json:"tools"`
		MaxTokens         int               `json:"max_tokens"`
		MaxCompletionToks int               `json:"max_completion_tokens"`
		Options           struct {
			NumPredict int `json:"num_predict"`
		} `json:"options"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return in
	}
	if len(body.Tools) > 0 {
		in.HasTools = true
		var tb strings.Builder
		for _, t := range body.Tools {
			tb.Write(t)
			tb.WriteByte(' ')
		}
		in.ToolText = strings.ToLower(tb.String())
	}
	var all strings.Builder
	latest := ""
	for _, m := range body.Messages {
		if len(m.ToolCalls) > 0 || m.Role == "tool" {
			// Tool-shaped history is an agent turn too.
			in.HasTools = true
		}
		t := messageText(m.Content)
		if t == "" {
			continue
		}
		all.WriteString(t)
		all.WriteByte('\n')
		if m.Role == "user" {
			latest = t
		}
	}
	in.NumMessages = len(body.Messages)
	if len(body.Prompt) > 0 {
		var p string
		if err := json.Unmarshal(body.Prompt, &p); err == nil && p != "" {
			all.WriteString(p)
			if latest == "" {
				latest = p
			}
			if in.NumMessages == 0 {
				in.NumMessages = 1
			}
		}
	}
	in.LatestUser = latest
	in.AllText = all.String()
	in.LatestUserTokens = len(latest) / 4
	switch {
	case body.MaxTokens > 0:
		in.MaxTokens = body.MaxTokens
	case body.MaxCompletionToks > 0:
		in.MaxTokens = body.MaxCompletionToks
	case body.Options.NumPredict > 0:
		in.MaxTokens = body.Options.NumPredict
	}
	return in
}

// --- code signals (27.3 rule 2) ---

type codeSignals struct {
	Fence bool
	Diff  bool
	Stack bool
	Ratio float64 // share of non-empty lines that look like code
	Lines int
}

func (s codeSignals) dominant() bool { return s.Lines >= 3 && s.Ratio >= 0.5 }
func (s codeSignals) any() bool      { return s.Fence || s.Diff || s.Stack || s.dominant() }

var (
	stackAtLine  = regexp.MustCompile(`(?m)^\s+at\s+[\w.$<>]+\(`)
	stackPyFile  = regexp.MustCompile(`File "[^"]+", line \d+`)
	codeLineHead = regexp.MustCompile(`^(func|def|return|import|from|class|if|for|while|var|let|const|public|private|protected|static|package|fn|pub|async|await|else|try|catch|switch|case|echo|print)\b`)
)

// looksCodeLine is a deliberately small heuristic: a line counts as
// code-like when it opens with a common keyword, ends in a brace or
// semicolon, or carries an assignment / arrow operator.
func looksCodeLine(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	if codeLineHead.MatchString(t) {
		return true
	}
	if strings.HasSuffix(t, "{") || strings.HasSuffix(t, "}") || strings.HasSuffix(t, ";") {
		return true
	}
	return strings.Contains(t, " := ") || strings.Contains(t, " => ") || strings.Contains(t, "->")
}

func analyzeCode(text string) codeSignals {
	var s codeSignals
	if strings.Contains(text, "```") {
		s.Fence = true
	}
	if strings.Contains(text, "Traceback (most recent call last)") || strings.Contains(text, "panic:") ||
		stackAtLine.MatchString(text) || stackPyFile.MatchString(text) {
		s.Stack = true
	}
	code := 0
	for _, line := range strings.Split(text, "\n") {
		lt := strings.TrimSpace(line)
		if strings.HasPrefix(lt, "diff --git ") || strings.HasPrefix(lt, "--- a/") ||
			strings.HasPrefix(lt, "+++ b/") || (strings.HasPrefix(lt, "@@ ") && strings.Contains(lt, " @@")) {
			s.Diff = true
		}
		if lt == "" {
			continue
		}
		s.Lines++
		if looksCodeLine(line) {
			code++
		}
	}
	if s.Lines > 0 {
		s.Ratio = float64(code) / float64(s.Lines)
	}
	return s
}

// toolCodeEditing reports whether the tool set advertises
// code-editing capability (27.3 rule 1's coder branch).
func (in classifyInput) toolCodeEditing() bool {
	if in.ToolText == "" {
		return false
	}
	for _, kw := range []string{"edit", "patch", "write", "str_replace", "apply", "file", "shell", "exec", "terminal", "code"} {
		if strings.Contains(in.ToolText, kw) {
			return true
		}
	}
	return false
}

// --- keyword features for the scored fallback ---

var reasoningKeywords = []string{
	"compare", "design", "debug", "plan", "prove", "explain why",
	"analyze", "analyse", "evaluate", "strategy", "tradeoff",
	"trade-off", "derive", "reason about", "pros and cons",
}

var codeKeywords = []string{
	"code", "function", "compile", "compiler", "syntax", "variable",
	"array", "null pointer", "segfault", "regex", "sql", "query",
	"script", "bug", "exception", "refactor", "loop", "method",
	"class", "api", "json", "stack overflow",
}

func keywordHits(text string, kws []string) int {
	hits := 0
	for _, kw := range kws {
		if strings.Contains(text, kw) {
			hits++
		}
	}
	return hits
}

// scoredClass is the 27.3 scored fallback: weighted features over
// the request, brain holding a prior as the safe generalist. Ties
// and low margins resolve to brain.
func scoredClass(in classifyInput) (class, via string) {
	latest := strings.ToLower(in.LatestUser)
	u, b, cd := 0.0, 1.0, 0.0 // brain prior
	switch {
	case in.EstInputTokens >= 4000:
		b += 2
	case in.EstInputTokens >= 1500:
		b += 1
	case in.EstInputTokens <= 200:
		u += 1
	}
	switch {
	case in.NumMessages >= 8:
		b += 1
	case in.NumMessages <= 2:
		u += 0.5
	}
	if h := keywordHits(latest, reasoningKeywords); h > 0 {
		if h > 3 {
			h = 3
		}
		b += 0.75 * float64(h)
	}
	if h := keywordHits(latest, codeKeywords); h > 0 {
		cd += 0.75 * float64(h)
	}
	if in.MaxTokens >= 4096 {
		b += 0.5
	}
	if in.LatestUserTokens >= 600 {
		b += 0.5
	}
	scores := map[string]float64{"utility": u, "brain": b, "coder": cd}
	best, second := "", -1.0
	for _, name := range classOrder {
		if s := scores[name]; s > second {
			if s > scores[best] || best == "" {
				second = scores[best]
				if best == "" {
					second = -1
				}
				best = name
			} else {
				second = s
			}
		}
	}
	if best != "brain" && scores[best]-second < 0.5 {
		return "brain", "scored:tie-brain"
	}
	return best, "scored"
}

// classContext returns the usable context (tokens) a class has,
// and whether it is known at all. A backend contributes its
// declared max_context only for the class whose model on that
// backend is the backend's default model — max_context describes
// the context of the model a backend is built around (section 23:
// an openai backend's context length is its launch property).
// With no contributing backend the context is unknown, and an
// unknown context never excludes a class: gondola does not guess
// (the same posture as the 26.5 fit ceiling).
func (c *Config) classContext(class string) (int, bool) {
	best := 0
	for _, name := range c.BackendNames() {
		b := c.Backends[name]
		if b.MaxContext <= 0 {
			continue
		}
		if c.Roles[class].Model(name) != b.DefaultModel {
			continue
		}
		if b.MaxContext > best {
			best = b.MaxContext
		}
	}
	return best, best > 0
}

func (c *Config) classFits(class string, estInputTokens int) bool {
	cap, known := c.classContext(class)
	return !known || estInputTokens <= cap
}

// escalateForContext applies 27.3 rule 3: starting from class, walk
// up to the next class that can hold the estimated prompt. When no
// class provably fits, the highest class stands — it has the best
// chance, and serving (or failing loudly) is routing's job.
func (c *Config) escalateForContext(class string, estInputTokens int) (string, bool) {
	if c.classFits(class, estInputTokens) {
		return class, false
	}
	for r := classRank(class) + 1; r < len(classOrder); r++ {
		if c.classFits(classOrder[r], estInputTokens) {
			return classOrder[r], true
		}
	}
	if class != "coder" {
		return "coder", true
	}
	return class, false
}

// classification is the classifier's verdict: the chosen class, the
// rule that produced it, and the features the log line reports.
type classification struct {
	Class     string
	Via       string
	HasTools  bool
	CodeRatio float64
	Reasoning int // reasoning-keyword hits in the latest user message
	EstInput  int
	Messages  int
	MaxTokens int
}

// classifyRequest is the Phase 1 classifier (27.3 + 27.4): hard
// rules in order, then the scored fallback, then context-fit
// escalation, then the caller's floor. It is a pure function of
// the config, the policy, and the parsed request.
func (c *Config) classifyRequest(policy AutoCfg, in classifyInput) classification {
	latest := analyzeCode(in.LatestUser)
	res := classification{
		HasTools: in.HasTools, CodeRatio: latest.Ratio,
		EstInput: in.EstInputTokens, Messages: in.NumMessages, MaxTokens: in.MaxTokens,
	}
	// Reasoning signals use the scored fallback's own keyword set
	// (no second list): a message carrying any of them is never
	// short-and-simple, however short it is — rule 4 yields and
	// the scored fallback weighs the signals instead.
	res.Reasoning = keywordHits(strings.ToLower(in.LatestUser), reasoningKeywords)
	switch {
	case in.HasTools && (in.toolCodeEditing() || latest.any() || analyzeCode(in.AllText).any()):
		// Rule 1, coder branch: an agent turn whose tools or
		// conversation carry code-editing signals.
		res.Class, res.Via = "coder", "hard:tools-coder"
	case in.HasTools:
		// Rule 1: tool payloads floor at brain.
		res.Class, res.Via = "brain", "hard:tools-floor"
	case latest.Fence:
		res.Class, res.Via = "coder", "hard:code-fence"
	case latest.Diff:
		res.Class, res.Via = "coder", "hard:code-diff"
	case latest.Stack:
		res.Class, res.Via = "coder", "hard:code-stack"
	case latest.dominant():
		res.Class, res.Via = "coder", "hard:code-dominant"
	case res.Reasoning == 0 && in.LatestUserTokens < policy.ClassifyShortTokens && in.NumMessages <= 4:
		// Rule 4: short and simple — and free of reasoning
		// signals. A short question that asks for analysis, a
		// comparison, or a plan is brain work at any length.
		res.Class, res.Via = "utility", "hard:short-simple"
	default:
		res.Class, res.Via = scoredClass(in)
	}
	// Rule 3: context fit can only escalate.
	if esc, changed := c.escalateForContext(res.Class, in.EstInputTokens); changed {
		res.Class, res.Via = esc, "hard:context-fit"
	}
	// 27.4: the caller's floor can only raise the class.
	if min := normalizeClass(in.MinClass); min != "" && classRank(res.Class) < classRank(min) {
		res.Class, res.Via = min, "floor:x-min-class"
	}
	// The class must be a role the operator actually defined;
	// otherwise fall to the nearest defined class (brain first,
	// the safe generalist). With none defined there is nothing to
	// classify into, and the caller treats the request as
	// unclassified.
	if _, ok := c.Roles[res.Class]; !ok {
		res.Class = ""
		for _, alt := range []string{"brain", "utility", "coder"} {
			if _, ok := c.Roles[alt]; ok {
				res.Class = alt
				break
			}
		}
	}
	return res
}

// formatClassify renders the CLASSIFY log line (27.3): the trigger
// model as requested, the chosen class, the deciding rule, and the
// features that decided it.
func formatClassify(requested string, res classification) string {
	if requested == "" {
		requested = "(none)"
	}
	return fmt.Sprintf("CLASSIFY model=%s class=%s via=%s features=[tools=%v code=%.2f reason=%d len=%d hist=%d maxtok=%d]",
		requested, res.Class, res.Via, res.HasTools, res.CodeRatio, res.Reasoning, res.EstInput, res.Messages, res.MaxTokens)
}
