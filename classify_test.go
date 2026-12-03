package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Section 27 tests: the Phase 1 classifier's tabletop corpus
// (27.7), the X-Min-Class floor, the context-fit escalation, the
// guarantee that named / pinned requests route exactly as v0.12.0,
// and the 27.9 response-completion activity entry.

// classifyTestConfig declares different contexts per class home:
// utility's model is Anton's default (max_context 8192), brain's
// Jarvis model is Jarvis's default (max_context 16384), and no
// backend's default is the coder model, so coder's context is
// unknown — and an unknown context never excludes (27.3 rule 3).
func classifyTestConfig(t *testing.T) *Config {
	t.Helper()
	cfgText := `
backends:
  Anton: {url: "http://127.0.0.1:1", default_model: "qwen3:4b-instruct", max_context: 8192}
  Jarvis: {url: "http://127.0.0.1:2", default_model: "qwen3:14b", max_context: 16384}
roles:
  brain: {default: "qwen3:8b", overrides: {Jarvis: "qwen3:14b"}}
  coder: "qwen3-coder:30b"
  utility: "qwen3:4b-instruct"
default_mode: auto
modes:
  auto: {default: Anton, policy: auto}
server:
  state_file: "` + filepath.Join(t.TempDir(), "mode.json") + `"
`
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func classifyBody(t *testing.T, c *Config, body, minClass string) classification {
	t.Helper()
	policy, ok := c.Modes["auto"].autoPolicy()
	if !ok {
		t.Fatal("test config should declare an auto policy")
	}
	return c.classifyRequest(policy, parseClassifyInput([]byte(body), minClass))
}

func chatBody(user string) string {
	return fmt.Sprintf(`{"model":"auto","messages":[{"role":"user","content":%s}]}`, jsonString(user))
}

func jsonString(s string) string {
	b := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\t", "\\t")
	return "\"" + b.Replace(s) + "\""
}

func TestClassifyToolPayloadFloorsAtBrain(t *testing.T) {
	c := classifyTestConfig(t)
	body := `{"model":"auto","tools":[{"type":"function","function":{"name":"read_calendar","description":"Read calendar events"}}],"messages":[{"role":"user","content":"What is on my calendar tomorrow?"}]}`
	res := classifyBody(t, c, body, "")
	if res.Class != "brain" || res.Via != "hard:tools-floor" {
		t.Fatalf("Hermes-style tool turn: got %s via %s, want brain via hard:tools-floor", res.Class, res.Via)
	}
}

func TestClassifyToolPayloadWithEditToolsIsCoder(t *testing.T) {
	c := classifyTestConfig(t)
	body := `{"model":"auto","tools":[{"type":"function","function":{"name":"str_replace_editor","description":"Create and edit text files"}}],"messages":[{"role":"user","content":"Fix the bug in main.go"}]}`
	res := classifyBody(t, c, body, "")
	if res.Class != "coder" || res.Via != "hard:tools-coder" {
		t.Fatalf("code-editing tool turn: got %s via %s, want coder via hard:tools-coder", res.Class, res.Via)
	}
}

func TestClassifyCodeSignals(t *testing.T) {
	c := classifyTestConfig(t)
	cases := []struct{ name, body, via string }{
		{"fence", chatBody("Why does this fail?\n```go\nfunc main() {}\n```"), "hard:code-fence"},
		{"diff", chatBody("Review this change:\ndiff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -1,2 +1,2 @@\n-old\n+new"), "hard:code-diff"},
		{"stack", chatBody("My app crashed:\nTraceback (most recent call last):\n  File \"app.py\", line 10, in <module>\nValueError: bad input"), "hard:code-stack"},
		{"dominant", chatBody("func parse() {\n  x := compute();\n  return x;\n}\nvar y = 3;"), "hard:code-dominant"},
	}
	for _, tc := range cases {
		res := classifyBody(t, c, tc.body, "")
		if res.Class != "coder" || res.Via != tc.via {
			t.Errorf("%s: got %s via %s, want coder via %s", tc.name, res.Class, res.Via, tc.via)
		}
	}
}

func TestClassifyOneLineFactualIsUtility(t *testing.T) {
	c := classifyTestConfig(t)
	res := classifyBody(t, c, chatBody("What is the capital of France?"), "")
	t.Log(formatClassify("auto", res))
	if res.Class != "utility" || res.Via != "hard:short-simple" {
		t.Fatalf("one-line factual: got %s via %s, want utility via hard:short-simple", res.Class, res.Via)
	}
	if res.Reasoning != 0 {
		t.Fatalf("one-line factual: reasoning hits = %d, want 0", res.Reasoning)
	}
}

func TestClassifyShortReasoningAskSkipsShortSimple(t *testing.T) {
	c := classifyTestConfig(t)
	// Live-battery regression (v0.13.0): this 51-token ask is
	// under the short threshold, but it is dense in reasoning
	// signals — rule 4 must not fire. The scored fallback weighs
	// the signals and lands on brain.
	res := classifyBody(t, c, chatBody("Compare the tradeoffs of solar versus wind power for a small desert town, considering installation cost, reliability, maintenance burden, land use, and intermittency in your analysis and planning"), "")
	t.Log(formatClassify("auto", res))
	if res.Via == "hard:short-simple" || res.Class == "utility" {
		t.Fatalf("short reasoning ask: got %s via %s, want the scored fallback, not short-simple utility", res.Class, res.Via)
	}
	if res.Class != "brain" || !strings.HasPrefix(res.Via, "scored") {
		t.Fatalf("short reasoning ask: got %s via %s, want brain via scored", res.Class, res.Via)
	}
	if res.Reasoning == 0 {
		t.Fatal("short reasoning ask: reasoning feature not recorded in the verdict")
	}
}

func TestClassifySingleWeakKeywordSkipsShortSimple(t *testing.T) {
	c := classifyTestConfig(t)
	// One reasoning keyword in an otherwise plain short question:
	// the exemption still applies — the scored fallback decides,
	// whatever its weights produce — and the hard rule never runs.
	res := classifyBody(t, c, chatBody("Can you explain why the sky is blue?"), "")
	t.Log(formatClassify("auto", res))
	if res.Via == "hard:short-simple" {
		t.Fatalf("single weak keyword: took hard:short-simple, want the scored fallback (got %s via %s)", res.Class, res.Via)
	}
	if !strings.HasPrefix(res.Via, "scored") {
		t.Fatalf("single weak keyword: got %s via %s, want a scored verdict", res.Class, res.Via)
	}
}

func TestClassifyLongContextEscalates(t *testing.T) {
	c := classifyTestConfig(t)
	// ~11k estimated input tokens of history, a short final ask:
	// rule 4 would pick utility, but utility's usable context is
	// 8192 — rule 3 escalates to brain (16384, fits).
	big := strings.Repeat("word ", 9000)
	body := fmt.Sprintf(`{"model":"auto","messages":[{"role":"user","content":%s},{"role":"assistant","content":"Noted."},{"role":"user","content":"Summarize the above in one sentence."}]}`, jsonString(big))
	res := classifyBody(t, c, body, "")
	if res.Class != "brain" || res.Via != "hard:context-fit" {
		t.Fatalf("long context: got %s via %s, want brain via hard:context-fit", res.Class, res.Via)
	}
	// ~20k tokens exceeds brain's 16384 too; coder's context is
	// unknown, and unknown never excludes — coder is the next
	// class that fits.
	huge := strings.Repeat("word ", 16000)
	body = fmt.Sprintf(`{"model":"auto","messages":[{"role":"user","content":%s},{"role":"assistant","content":"Noted."},{"role":"user","content":"Summarize the above in one sentence."}]}`, jsonString(huge))
	res = classifyBody(t, c, body, "")
	if res.Class != "coder" || res.Via != "hard:context-fit" {
		t.Fatalf("huge context: got %s via %s, want coder via hard:context-fit", res.Class, res.Via)
	}
}

func TestClassifyMultiTurnChatIsBrain(t *testing.T) {
	c := classifyTestConfig(t)
	turns := []string{
		"We went to the lake on Saturday and the water was freezing.",
		"That sounds brisk. Did anyone actually swim?",
		"The kids did, for about five minutes, then demanded hot chocolate.",
		"Classic. Did you bring the thermos this time?",
		"Forgot it again, so we drove to the little cafe by the marina.",
		"The one with the blue awning and the grumpy cat?",
		"That is the one. The cat supervised our table the whole time.",
		"And the drive home was quiet, I hope.",
		"Very quiet. Both kids asleep before we reached the highway.",
		"Sounds like a good day overall, then.",
	}
	var msgs []string
	for i, text := range turns {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, fmt.Sprintf(`{"role":%q,"content":%s}`, role, jsonString(text)))
	}
	body := `{"model":"auto","messages":[` + strings.Join(msgs, ",") + `]}`
	res := classifyBody(t, c, body, "")
	if res.Class != "brain" || res.Via != "scored" {
		t.Fatalf("multi-turn chat: got %s via %s, want brain via scored", res.Class, res.Via)
	}
}

func TestClassifyScoredFallback(t *testing.T) {
	c := classifyTestConfig(t)
	// A long debugging narrative with no fence, diff, or trace:
	// over the short-simple threshold, dense in code keywords.
	debugStory := "I have been chasing this all afternoon: my sort function keeps throwing a null pointer exception whenever the input array is already sorted in reverse order, and the compiler also warns that the loop variable is unused. The method works fine on small inputs but the exception shows up once the array passes a few hundred entries, and the error message points at a line that should not even run in that branch. I already checked the obvious things twice and the behaviour makes no sense to me."
	res := classifyBody(t, c, chatBody(debugStory), "")
	if res.Class != "coder" || res.Via != "scored" {
		t.Fatalf("scored code narrative: got %s via %s, want coder via scored", res.Class, res.Via)
	}
	// A long reasoning ask: dense in reasoning keywords, no code.
	reasoning := "I want you to compare the two migration approaches for our team wiki in real depth: design a fair way to evaluate them, lay out a plan for the trial period, and prove that the second approach terminates for every page shape we have. There are tradeoffs in cost, in how much retraining people need, and in how the search index behaves afterwards, so I need the reasoning laid out carefully rather than a one-line verdict. The board will ask hard questions about the strategy, so the analysis has to hold up under pressure and cover the failure cases too."
	res = classifyBody(t, c, chatBody(reasoning), "")
	if res.Class != "brain" || res.Via != "scored" {
		t.Fatalf("scored reasoning: got %s via %s, want brain via scored", res.Class, res.Via)
	}
}

func TestClassifyMinClassFloor(t *testing.T) {
	c := classifyTestConfig(t)
	factual := chatBody("What is the capital of France?")
	// The floor raises, never lowers.
	res := classifyBody(t, c, factual, "brain")
	if res.Class != "brain" || res.Via != "floor:x-min-class" {
		t.Fatalf("floor brain over factual: got %s via %s, want brain via floor:x-min-class", res.Class, res.Via)
	}
	toolBody := `{"model":"auto","tools":[{"type":"function","function":{"name":"read_calendar","description":"Read calendar events"}}],"messages":[{"role":"user","content":"What is on my calendar tomorrow?"}]}`
	res = classifyBody(t, c, toolBody, "coder")
	if res.Class != "coder" || res.Via != "floor:x-min-class" {
		t.Fatalf("floor coder over tool turn: got %s via %s, want coder via floor:x-min-class", res.Class, res.Via)
	}
	// A floor below the verdict changes nothing.
	res = classifyBody(t, c, chatBody("Why does this fail?\n```go\nfunc main() {}\n```"), "utility")
	if res.Class != "coder" || res.Via != "hard:code-fence" {
		t.Fatalf("floor utility under coder verdict: got %s via %s, want coder via hard:code-fence", res.Class, res.Via)
	}
	// An unrecognised floor value is not a class; it is ignored.
	res = classifyBody(t, c, factual, "banana")
	if res.Class != "utility" || res.Via != "hard:short-simple" {
		t.Fatalf("invalid floor: got %s via %s, want utility via hard:short-simple", res.Class, res.Via)
	}
	// "heavy" is accepted as the coder alias.
	res = classifyBody(t, c, factual, "heavy")
	if res.Class != "coder" || res.Via != "floor:x-min-class" {
		t.Fatalf("floor heavy alias: got %s via %s, want coder via floor:x-min-class", res.Class, res.Via)
	}
}

func TestFormatClassifyLine(t *testing.T) {
	res := classification{Class: "coder", Via: "hard:code-fence", CodeRatio: 0.81, EstInput: 412, Messages: 1}
	line := formatClassify("auto", res)
	for _, want := range []string{"CLASSIFY model=auto", "class=coder", "via=hard:code-fence", "tools=false", "code=0.81", "reason=0", "len=412"} {
		if !strings.Contains(line, want) {
			t.Errorf("CLASSIFY line %q missing %q", line, want)
		}
	}
	if line := formatClassify("", res); !strings.Contains(line, "model=(none)") {
		t.Errorf("model-less CLASSIFY line should name the trigger (none): %q", line)
	}
}

func TestClassifyShortTokensConfig(t *testing.T) {
	if got := (AutoCfg{}).withDefaults().ClassifyShortTokens; got != defaultClassifyShortTokens {
		t.Fatalf("default classify_short_tokens = %d, want %d", got, defaultClassifyShortTokens)
	}
	bad := strings.Replace(classifyCfgYAML(120), "classify_short_tokens: 120", "classify_short_tokens: -5", 1)
	if _, err := parseConfig([]byte(bad)); err == nil {
		t.Fatal("negative classify_short_tokens should be a config error")
	}
	cfg, err := parseConfig([]byte(classifyCfgYAML(30)))
	if err != nil {
		t.Fatal(err)
	}
	policy, _ := cfg.Modes["auto"].autoPolicy()
	if policy.ClassifyShortTokens != 30 {
		t.Fatalf("configured threshold = %d, want 30", policy.ClassifyShortTokens)
	}
}

func classifyCfgYAML(threshold int) string {
	return fmt.Sprintf(`
backends:
  Anton: {url: "http://127.0.0.1:1", default_model: "qwen3:8b"}
roles:
  brain: "qwen3:8b"
  coder: "qwen3-coder:30b"
  utility: "qwen3:4b-instruct"
default_mode: auto
modes:
  auto: {default: Anton, policy: auto, auto: {classify_short_tokens: %d}}
server:
  state_file: "/tmp/mode.json"
`, threshold)
}

// --- live httptest: classification steers model-less requests,
// and named / pinned requests route exactly as v0.12.0 ---

func TestClassifyLiveModelLessRequests(t *testing.T) {
	rec := &servedRecorder{served: map[string][]string{}}
	anton := autoBackend(rec, "Anton", map[string]int64{"qwen3:8b": 6 << 30, "qwen3:4b-instruct": 3 << 30})
	defer anton.Close()
	jarvis := autoBackend(rec, "Jarvis", map[string]int64{"qwen3-coder:30b": 10 << 30})
	defer jarvis.Close()
	d := liveAutoDispatcher(t, anton.URL, jarvis.URL)

	// Code fence, model "auto": classified coder; the section 26
	// scorer then picks Jarvis, where the coder model is resident.
	body := `{"model":"auto","prompt":"Fix this:\n` + "```go" + `\nfunc f() {}\n` + "```" + `"}`
	if r := postGenerate(t, d, body, ""); r.Code != http.StatusOK {
		t.Fatalf("classified coder: status %d body %s", r.Code, r.Body.String())
	}
	if got := rec.get("Jarvis"); len(got) != 1 || got[0] != "qwen3-coder:30b" {
		t.Fatalf("classified coder: Jarvis served %v, want [qwen3-coder:30b]", got)
	}
	// One-line factual, no model at all: classified utility and
	// served by Anton, where the utility model is resident.
	if r := postGenerate(t, d, `{"prompt":"What is the capital of France?"}`, ""); r.Code != http.StatusOK {
		t.Fatalf("classified utility: status %d body %s", r.Code, r.Body.String())
	}
	if got := rec.get("Anton"); len(got) != 1 || got[0] != "qwen3:4b-instruct" {
		t.Fatalf("classified utility: Anton served %v, want [qwen3:4b-instruct]", got)
	}
	// The route entries record class + rule next to the auto verdict.
	found := map[string]bool{}
	for _, e := range d.activity.recent(50) {
		if e.Kind != "route" {
			continue
		}
		if strings.Contains(e.Shadow, "classify: class=coder via=hard:code-fence") {
			found["coder"] = true
		}
		if strings.Contains(e.Shadow, "classify: class=utility via=hard:short-simple") {
			found["utility"] = true
		}
	}
	if !found["coder"] || !found["utility"] {
		t.Fatalf("activity entries missing classify records: %v", found)
	}
}

func TestClassifyLeavesNamedAndPinnedRequestsAlone(t *testing.T) {
	rec := &servedRecorder{served: map[string][]string{}}
	anton := autoBackend(rec, "Anton", map[string]int64{"qwen3:8b": 6 << 30})
	defer anton.Close()
	jarvis := autoBackend(rec, "Jarvis", map[string]int64{"qwen3-coder:30b": 10 << 30})
	defer jarvis.Close()
	d := liveAutoDispatcher(t, anton.URL, jarvis.URL)

	// Named role with code in the prompt: classification must not
	// fire — brain routes exactly as in v0.12.0.
	if r := postGenerate(t, d, `{"model":"brain","prompt":"Fix this:\n`+"```go"+`\nfunc f() {}\n`+"```"+`"}`, ""); r.Code != http.StatusOK {
		t.Fatalf("named role: status %d", r.Code)
	}
	if got := rec.get("Anton"); len(got) != 1 || got[0] != "qwen3:8b" {
		t.Fatalf("named role: Anton served %v, want [qwen3:8b]", got)
	}
	// Named model: pass-through, unclassified.
	if r := postGenerate(t, d, `{"model":"qwen3:8b","prompt":"hi"}`, ""); r.Code != http.StatusOK {
		t.Fatalf("named model: status %d", r.Code)
	}
	if got := rec.get("Anton"); len(got) != 2 || got[1] != "qwen3:8b" {
		t.Fatalf("named model: Anton served %v, want the exact model again", got)
	}
	// Pinned model-less: the pin decides, exactly as v0.12.0 —
	// Jarvis serves its default, classification does not fire.
	if r := postGenerate(t, d, `{"prompt":"What is the capital of France?"}`, "Jarvis"); r.Code != http.StatusOK {
		t.Fatalf("pinned model-less: status %d", r.Code)
	}
	if got := rec.get("Jarvis"); len(got) != 1 || got[0] != "qwen3:14b" {
		t.Fatalf("pinned model-less: Jarvis served %v, want [qwen3:14b]", got)
	}
	// No route entry may carry a classify record.
	for _, e := range d.activity.recent(50) {
		if e.Kind == "route" && strings.Contains(e.Shadow, "classify:") {
			t.Fatalf("named/pinned request was classified: %+v", e)
		}
	}
	// In a NON-auto mode, model "auto" is an ordinary (unknown)
	// explicit model name, passed through as in v0.12.0.
	if err := d.modes.Set("home"); err != nil {
		t.Fatal(err)
	}
	if r := postGenerate(t, d, `{"model":"auto","prompt":"hi"}`, ""); r.Code != http.StatusOK {
		t.Fatalf("non-auto mode model=auto: status %d", r.Code)
	}
	if got := rec.get("Anton"); len(got) != 3 || got[2] != "auto" {
		t.Fatalf("non-auto mode: Anton served %v, want the literal model name passed through", got)
	}
}

// --- section 27.9: response-completion activity entries ---

func completionDispatcher(t *testing.T, backendURL string) *Dispatcher {
	t.Helper()
	cfgText := `
backends:
  main:
    url: %s
    default_model: dm
default_mode: home
modes:
  home:
    default: main
server:
  state_file: %s
`
	cfgText = strings.Replace(cfgText, "%s", backendURL, 1)
	cfgText = strings.Replace(cfgText, "%s", filepath.Join(t.TempDir(), "mode.json"), 1)
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	return NewDispatcher(cfg)
}

func findResponseEntry(t *testing.T, d *Dispatcher) activityEntry {
	t.Helper()
	for _, e := range d.activity.recent(10) {
		if e.Kind == "response" {
			return e
		}
	}
	t.Fatalf("no response entry in %+v", d.activity.recent(10))
	return activityEntry{}
}

func TestProxyCompletionEntryNonStreaming(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			_, _ = w.Write([]byte(`{"version":"fake"}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":40}}`))
	}))
	defer backend.Close()
	d := completionDispatcher(t, backend.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"dm","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	d.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy: got %d", rec.Code)
	}
	e := findResponseEntry(t, d)
	if e.Backend != "main" || e.Served != "dm" || e.Status != http.StatusOK {
		t.Fatalf("response entry identity: %+v", e)
	}
	if e.EvalCount != 40 || e.PromptEvalCount != 10 {
		t.Fatalf("response entry usage: %+v, want 40 completion / 10 prompt", e)
	}
	if !strings.Contains(e.Detail, "response complete: 40 tokens (10 prompt)") {
		t.Fatalf("response entry detail: %q", e.Detail)
	}
}

func TestProxyCompletionEntryStreamingNoUsage(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			_, _ = w.Write([]byte(`{"version":"fake"}`))
			return
		}
		fl, _ := w.(http.Flusher)
		for i := 0; i < 3; i++ {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(30 * time.Millisecond)
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	defer backend.Close()
	d := completionDispatcher(t, backend.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"dm","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	d.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy: got %d", rec.Code)
	}
	e := findResponseEntry(t, d)
	if e.EvalCount != 0 {
		t.Fatalf("streamed without usage: EvalCount = %d, want 0", e.EvalCount)
	}
	if e.Chunks < 2 {
		t.Fatalf("streamed without usage: Chunks = %d, want >= 2", e.Chunks)
	}
	if !strings.Contains(e.Detail, "chunks (no usage reported)") {
		t.Fatalf("response entry detail: %q", e.Detail)
	}
}
