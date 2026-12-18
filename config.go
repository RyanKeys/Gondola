package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// BackendCfg is one PC/GPU serving models. Dialect selects the API
// the backend speaks (SPEC.md section 23): "ollama" (the default
// when absent) or "openai" for an OpenAI-compatible server such as
// PolyStrata. APIKey is gondola's Bearer credential to an openai
// backend; MaxContext is informational only (shown in the console)
// — an openai backend's context length is its launch property.
//
// Group, AgentURL, AgentToken, and AgentName implement engine
// groups (SPEC.md section 25): backends sharing a Group name share
// one physical GPU, at most one of them resident at a time. Before
// routing to a grouped backend that is not resident, gondola asks
// the group's agent (AgentURL, Bearer AgentToken) to switch to the
// backend's AgentName — the name the agent knows it by.
type BackendCfg struct {
	URL           string   `yaml:"url" json:"url"`
	MAC           string   `yaml:"mac" json:"mac"`
	WOLBroadcasts []string `yaml:"wol_broadcasts" json:"wol_broadcasts"`
	DefaultModel  string   `yaml:"default_model" json:"default_model"`
	ModelPrefixes []string `yaml:"model_prefixes" json:"model_prefixes"`
	Dialect       string   `yaml:"dialect" json:"dialect"`
	APIKey        string   `yaml:"api_key" json:"api_key"`
	MaxContext    int      `yaml:"max_context" json:"max_context"`
	Group         string   `yaml:"group" json:"group"`
	AgentURL      string   `yaml:"agent_url" json:"agent_url"`
	AgentToken    string   `yaml:"agent_token" json:"agent_token"`
	AgentName     string   `yaml:"agent_name" json:"agent_name"`
	// VRAMGB and Tier are auto-routing (section 26) capability
	// facts: the backend's GPU memory in GiB (the fit ceiling) and
	// its capability tier ("light" or "heavy", the throughput
	// prior when nothing has been measured). Both are optional;
	// a zero VRAMGB means "no fit ceiling known", an empty Tier
	// means the neutral prior.
	VRAMGB int    `yaml:"vram_gb" json:"vram_gb,omitempty"`
	Tier   string `yaml:"tier" json:"tier,omitempty"`
	// Warm lists the exact model names gondola keeps loaded on
	// this backend (section 24). Router (openai-dialect)
	// backends only; absent or empty disables the feature for
	// the backend.
	Warm []string `yaml:"warm" json:"warm,omitempty"`
	// ReleaseOnModeExit is the section 29 opt-out. It is a
	// pointer so an explicit false survives YAML and settings
	// round trips distinctly from absence: absent (and true)
	// releases a router backend when it leaves the active set;
	// false leaves its models resident.
	ReleaseOnModeExit *bool `yaml:"release_on_mode_exit,omitempty" json:"release_on_mode_exit,omitempty"`
	// Serving is the llama.cpp router serving block (section 28):
	// the per-model spawn parameters gondola desires, renders into
	// the router's presets file, applies, and watches for drift.
	// Nil on backends gondola does not serving-manage.
	Serving *ServingCfg `yaml:"serving,omitempty" json:"serving,omitempty"`
}

// ServingCfg is one backend's serving block (section 28.4). Models
// keys are router model ids (the names in the router's /models),
// not gondola role names: serving is a property of the engine, not
// of the routing. Tier "auto" applies through the backend's §25
// agent channel (AgentURL/AgentToken); tier "manual" stages the
// rendered preset for the operator to apply.
type ServingCfg struct {
	Tier           string                             `yaml:"tier" json:"tier"`
	PresetPath     string                             `yaml:"preset_path" json:"preset_path"`
	ExpectedMinCtx int                                `yaml:"expected_min_ctx" json:"expected_min_ctx,omitempty"`
	Models         map[string]map[string]ServingParam `yaml:"models" json:"models"`
}

// ServingParam is one serving parameter value. Parameters are a
// closed set of ints and strings (section 28.3); the value is held
// as its literal text so YAML, JSON, preset rendering, and spawn
// arguments all compare the same bytes. Unmarshal accepts a bare
// number in JSON (the settings document may carry either form).
type ServingParam string

func (p *ServingParam) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("serving parameter value must be a scalar, got %q", value.Value)
	}
	*p = ServingParam(value.Value)
	return nil
}

func (p *ServingParam) UnmarshalJSON(raw []byte) error {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		*p = ServingParam(s)
		return nil
	}
	*p = ServingParam(strings.TrimSpace(string(raw)))
	return nil
}

// Int returns the parameter's integer value and whether it parses
// as one.
func (p ServingParam) Int() (int, bool) {
	n, err := strconv.Atoi(string(p))
	return n, err == nil
}

// IsOpenAI reports whether the backend speaks the OpenAI dialect.
func (b BackendCfg) IsOpenAI() bool { return b.Dialect == "openai" }

// releaseOnModeExit reports the section 29 default: release
// unless the backend explicitly opts out with false.
func (b BackendCfg) releaseOnModeExit() bool {
	return b.ReleaseOnModeExit == nil || *b.ReleaseOnModeExit
}

// RoleTarget is what a role resolves to. In YAML a role is either a
// plain model name (shorthand for Default alone) or a mapping with a
// default model plus per-backend overrides — for fleets where the best
// model for a job differs by machine.
type RoleTarget struct {
	Default   string            `yaml:"default" json:"default"`
	Overrides map[string]string `yaml:"overrides,omitempty" json:"overrides,omitempty"`
}

// UnmarshalYAML accepts both role forms: a scalar model name, or a
// mapping with default and overrides keys.
func (r *RoleTarget) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		r.Default = value.Value
		return nil
	}
	type plain RoleTarget // distinct type: no UnmarshalYAML recursion
	var p plain
	if err := value.Decode(&p); err != nil {
		return err
	}
	*r = RoleTarget(p)
	return nil
}

// Model returns the model this role serves on the given backend: the
// backend's override when one is set, else the default.
func (r RoleTarget) Model(backend string) string {
	if m, ok := r.Overrides[backend]; ok {
		return m
	}
	return r.Default
}

// ModeCfg assigns backends to request classes. Default is required;
// Roles may override individual roles; Wake gates Wake-on-LAN for the
// whole mode; PinDefaultModel rewrites any model to the chosen backend's
// default (benchmark isolation); TTL auto-returns to the default mode.
//
// Policy "auto" (section 26) marks a mode as defining an auto-routing
// policy. Defining an auto mode turns shadow evaluation on for every
// request in other modes; selecting the auto mode makes the policy
// steer, live (section 26.10): role and model-less requests go to
// the backend the policy scores best, with the mode's Default as
// the anti-flap incumbent and fallback.
type ModeCfg struct {
	Default         string            `yaml:"default" json:"default"`
	Wake            bool              `yaml:"wake" json:"wake"`
	PinDefaultModel bool              `yaml:"pin_default_model" json:"pin_default_model"`
	TTL             string            `yaml:"ttl" json:"ttl"`
	Roles           map[string]string `yaml:"roles" json:"roles"`
	Policy          string            `yaml:"policy" json:"policy,omitempty"`
	Auto            *AutoCfg          `yaml:"auto" json:"auto,omitempty"`
	TTLDur          time.Duration     `yaml:"-" json:"-"`
}

// AutoCfg is one auto-routing policy (section 26). WakeForRoles lists
// the roles allowed to wake a sleeping backend (light roles are not
// on it by default: they never wake the big machine). MinSavingPct is
// the anti-flap margin: a challenger must beat the actually-routed
// backend's expected time by at least this percentage to be the
// would-be winner. AllowSpill lifts the VRAM fit ceiling. The three
// penalty fields are the scoring constants, in seconds; zero means
// the documented default. ClassifyShortTokens is the section 27
// short-and-simple threshold: a model-less request whose latest user
// message estimates under it (with a short history, no tools, no
// code) classifies as utility.
type AutoCfg struct {
	WakeForRoles        []string `yaml:"wake_for_roles" json:"wake_for_roles,omitempty"`
	MinSavingPct        int      `yaml:"min_saving_pct" json:"min_saving_pct,omitempty"`
	AllowSpill          bool     `yaml:"allow_spill" json:"allow_spill,omitempty"`
	WakePenaltySec      float64  `yaml:"wake_penalty_sec" json:"wake_penalty_sec,omitempty"`
	ColdLoadPenaltySec  float64  `yaml:"cold_load_penalty_sec" json:"cold_load_penalty_sec,omitempty"`
	SwapPenaltySec      float64  `yaml:"swap_penalty_sec" json:"swap_penalty_sec,omitempty"`
	ClassifyShortTokens int      `yaml:"classify_short_tokens" json:"classify_short_tokens,omitempty"`
	// OutputPriorSamples is the window (in completed responses) of
	// the measured output prior (section 26.11a), and
	// OutputPriorMinSamples the number of samples after which that
	// prior is trusted; zero on either means the documented default.
	OutputPriorSamples    int `yaml:"output_prior_samples" json:"output_prior_samples,omitempty"`
	OutputPriorMinSamples int `yaml:"output_prior_min_samples" json:"output_prior_min_samples,omitempty"`
	// ResidencyCreditMinutes is the recency window (in minutes) of
	// the residency credit (section 26.11b): an openai-dialect
	// backend whose most recent completed response in the activity
	// ring served its configured default model within this window is
	// credited with residency; zero means the documented default.
	ResidencyCreditMinutes int `yaml:"residency_credit_minutes" json:"residency_credit_minutes,omitempty"`
	// FailureWindowSec is the sliding window (seconds) over which
	// recent routing failures count against a backend in auto
	// scoring. Zero means the documented default.
	FailureWindowSec float64 `yaml:"failure_window_sec" json:"failure_window_sec,omitempty"`
	// FailurePenaltySec is the expected-time penalty (seconds)
	// added per recent routing failure within the window. Zero
	// means the documented default.
	FailurePenaltySec float64 `yaml:"failure_penalty_sec" json:"failure_penalty_sec,omitempty"`
}

// Auto-policy defaults (section 26.4), applied by validation when a
// policy leaves a field at zero.
const (
	defaultMinSavingPct        = 20
	defaultWakePenaltySec      = 20.0
	defaultColdLoadPenaltySec  = 30.0
	defaultSwapPenaltySec      = 45.0
	defaultClassifyShortTokens = 120

	// Measured output prior (section 26.11a): the window of
	// completed responses the prior is computed over, and the
	// sample count after which it is trusted.
	defaultOutputPriorSamples    = 50
	defaultOutputPriorMinSamples = 5

	// Residency credit (section 26.11b): how recent the activity
	// ring's last completed response must be, in minutes, for an
	// openai-dialect backend to be credited with residency.
	defaultResidencyCreditMinutes = 60

	// Failure-aware routing: recent backend failures penalize the
	// scorer so unreachable backends are steered around. The
	// penalty decays linearly over the window (per failure).
	defaultFailureWindowSec  = 90.0
	defaultFailurePenaltySec = 120.0

	// Queue aging (section 30.2): the wait after which a queued
	// request's effective priority class rises one step.
	defaultQueueAgingSec = 300

	// Background output cap (section 31.1): the global ceiling
	// on a background-class request's output, in tokens — about
	// a minute of generation on the light backend, so a clamped
	// background generation's worst-case hold is bounded.
	defaultBackgroundOutputCap = 2048

	// Abort wait (section 31.2): the interactive queue wait, in
	// seconds, beyond which Gondola aborts one blocking
	// background generation. The per-backend abort cooldown is
	// the same span. There is deliberately no zero-means-off
	// encoding: a threshold beyond any plausible wait disables
	// the backstop in practice (section 31.2, decision D4).
	defaultAbortWaitSec = 60
)

// withDefaults returns the policy with every zero field replaced by
// its documented default.
func (a AutoCfg) withDefaults() AutoCfg {
	if len(a.WakeForRoles) == 0 {
		a.WakeForRoles = []string{"coder", "heavy"}
	}
	if a.MinSavingPct == 0 {
		a.MinSavingPct = defaultMinSavingPct
	}
	if a.WakePenaltySec == 0 {
		a.WakePenaltySec = defaultWakePenaltySec
	}
	if a.ColdLoadPenaltySec == 0 {
		a.ColdLoadPenaltySec = defaultColdLoadPenaltySec
	}
	if a.SwapPenaltySec == 0 {
		a.SwapPenaltySec = defaultSwapPenaltySec
	}
	if a.ClassifyShortTokens == 0 {
		a.ClassifyShortTokens = defaultClassifyShortTokens
	}
	if a.OutputPriorSamples == 0 {
		a.OutputPriorSamples = defaultOutputPriorSamples
	}
	if a.OutputPriorMinSamples == 0 {
		a.OutputPriorMinSamples = defaultOutputPriorMinSamples
	}
	if a.ResidencyCreditMinutes == 0 {
		a.ResidencyCreditMinutes = defaultResidencyCreditMinutes
	}
	if a.FailureWindowSec == 0 {
		a.FailureWindowSec = defaultFailureWindowSec
	}
	if a.FailurePenaltySec == 0 {
		a.FailurePenaltySec = defaultFailurePenaltySec
	}
	return a
}

// canWake reports whether a request in the named role ("" for a
// non-role request) may wake a sleeping backend under this policy.
func (a AutoCfg) canWake(role string) bool {
	for _, r := range a.WakeForRoles {
		if r == role {
			return true
		}
	}
	return false
}

// autoPolicy returns the mode's own auto policy with defaults
// applied, and true when the mode declares `policy: auto`.
func (m ModeCfg) autoPolicy() (AutoCfg, bool) {
	if m.Policy != "auto" {
		return AutoCfg{}, false
	}
	if m.Auto != nil {
		return m.Auto.withDefaults(), true
	}
	return AutoCfg{}.withDefaults(), true
}

// AutoPolicy returns the config's auto-routing policy and true when
// any mode declares `policy: auto`. When several do, the first in
// mode-name order wins, for determinism. The returned policy has its
// defaults applied. This is the policy shadow evaluation uses; live
// steering uses the current mode's own policy (ModeCfg.autoPolicy).
func (c *Config) AutoPolicy() (AutoCfg, bool) {
	for _, name := range c.ModeNames() {
		if p, ok := c.Modes[name].autoPolicy(); ok {
			return p, true
		}
	}
	return AutoCfg{}, false
}

// Config is the whole dispatcher configuration (SPEC.md section 4).
type Config struct {
	Backends    map[string]BackendCfg `yaml:"backends"`
	Roles       map[string]RoleTarget `yaml:"roles"`
	DefaultMode string                `yaml:"default_mode"`
	Modes       map[string]ModeCfg    `yaml:"modes"`
	// QueueAgingSec is the section 30.2 aging step, in seconds: a
	// queued request's effective priority class rises one step per
	// interval waited. Zero means the documented default (300);
	// negative is a startup error.
	QueueAgingSec int `yaml:"queue_aging_sec" json:"queue_aging_sec,omitempty"`
	// BackgroundOutputCap is the section 31.1 global ceiling on a
	// background-class request's output, in tokens. Zero means
	// the documented default (2048); negative is a startup error.
	BackgroundOutputCap int `yaml:"background_output_cap" json:"background_output_cap,omitempty"`
	// BackgroundOutputCaps is the section 31.1 per-role override
	// table: a role's entry replaces the global cap for that
	// role's background-class requests, and a role value of 0
	// exempts the role — its background requests are never
	// clamped. Overrides are the operator's grant, made here in
	// config; no client signal raises a cap. Negative values and
	// undefined roles are startup errors.
	BackgroundOutputCaps map[string]int `yaml:"background_output_caps" json:"background_output_caps,omitempty"`
	// AbortWaitSec is the section 31.2 preempt-by-abort
	// threshold, in seconds: an interactive request queued
	// behind background work for longer than this authorises
	// Gondola to abort the one background generation whose
	// release would admit it. Zero means the documented
	// default (60); negative is a startup error. There is no
	// "off" value — a threshold beyond any plausible wait is
	// the disable path (decision D4).
	AbortWaitSec int `yaml:"abort_wait_sec" json:"abort_wait_sec,omitempty"`
	Server       struct {
		Listen      string `yaml:"listen"`
		StateFile   string `yaml:"state_file"`
		WakeTimeout string `yaml:"wake_timeout"`
		AdminToken  string `yaml:"admin_token"`
	} `yaml:"server"`
	WakeTimeoutDur time.Duration `yaml:"-"`
}

// BackendNames returns backend names in deterministic (sorted) order.
func (c *Config) BackendNames() []string {
	names := make([]string, 0, len(c.Backends))
	for n := range c.Backends {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ModeNames returns mode names in deterministic (sorted) order.
func (c *Config) ModeNames() []string {
	names := make([]string, 0, len(c.Modes))
	for n := range c.Modes {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseConfig(raw)
}

// parseConfig unmarshals and validates config YAML (SPEC.md section 4).
// The web UI's config editor validates through this same path before a
// save is allowed to touch the file on disk.
func parseConfig(raw []byte) (*Config, error) {
	var c Config
	if err := yaml.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("config: parse: %w", err)
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// queueAging returns the section 30.2 aging step with the
// documented default applied when the field is zero or omitted.
func (c *Config) queueAging() time.Duration {
	if c.QueueAgingSec == 0 {
		return defaultQueueAgingSec * time.Second
	}
	return time.Duration(c.QueueAgingSec) * time.Second
}

// backgroundOutputCap returns the section 31.1 global background
// output ceiling with the documented default applied when the
// field is zero or omitted.
func (c *Config) backgroundOutputCap() int {
	if c.BackgroundOutputCap == 0 {
		return defaultBackgroundOutputCap
	}
	return c.BackgroundOutputCap
}

// abortWait returns the section 31.2 preempt-by-abort threshold
// with the documented default applied when the field is zero or
// omitted. The per-backend abort cooldown is the same span.
func (c *Config) abortWait() time.Duration {
	if c.AbortWaitSec == 0 {
		return defaultAbortWaitSec * time.Second
	}
	return time.Duration(c.AbortWaitSec) * time.Second
}

// backgroundCapFor returns the effective section 31.1 cap for a
// background-class request routed as the given role ("" when the
// request carries no role): the per-role override when the table
// names the role, else the global cap. The second return reports
// exemption — a role override of 0 means the operator exempted
// that role, and its background requests are never clamped.
func (c *Config) backgroundCapFor(role string) (cap int, exempt bool) {
	if role != "" {
		if v, ok := c.BackgroundOutputCaps[role]; ok {
			if v == 0 {
				return 0, true
			}
			return v, false
		}
	}
	return c.backgroundOutputCap(), false
}

func (c *Config) validate() error {
	if len(c.Backends) == 0 {
		return fmt.Errorf("config: at least one backend is required")
	}
	if c.QueueAgingSec < 0 {
		return fmt.Errorf("config: queue_aging_sec must not be negative")
	}
	if c.BackgroundOutputCap < 0 {
		return fmt.Errorf("config: background_output_cap must not be negative")
	}
	if c.AbortWaitSec < 0 {
		return fmt.Errorf("config: abort_wait_sec must not be negative")
	}
	for role, cap := range c.BackgroundOutputCaps {
		if cap < 0 {
			return fmt.Errorf("config: background_output_caps role %q must not be negative", role)
		}
		if _, ok := c.Roles[role]; !ok {
			return fmt.Errorf("config: background_output_caps names undefined role %q", role)
		}
	}
	for name, b := range c.Backends {
		if b.URL == "" {
			return fmt.Errorf("config: backend %q: url is required", name)
		}
		if b.DefaultModel == "" {
			return fmt.Errorf("config: backend %q: default_model is required", name)
		}
		switch b.Dialect {
		case "", "ollama", "openai":
		default:
			return fmt.Errorf("config: backend %q: dialect %q is not \"ollama\" or \"openai\"", name, b.Dialect)
		}
		if b.MaxContext < 0 {
			return fmt.Errorf("config: backend %q: max_context must not be negative", name)
		}
		if b.VRAMGB < 0 {
			return fmt.Errorf("config: backend %q: vram_gb must not be negative", name)
		}
		switch b.Tier {
		case "", "light", "heavy":
		default:
			return fmt.Errorf("config: backend %q: tier %q is not \"light\" or \"heavy\"", name, b.Tier)
		}
		if b.Serving != nil {
			if err := validateServing(name, b); err != nil {
				return err
			}
		}
		// Warm residency (section 24.2): exact model names, no
		// duplicates, and only on a router (openai-dialect)
		// backend — on any other backend the list would be a
		// silent no-op, which config validation exists to prevent.
		seenWarm := map[string]bool{}
		for _, m := range b.Warm {
			if m == "" {
				return fmt.Errorf("config: backend %q: warm entry must not be empty", name)
			}
			if seenWarm[m] {
				return fmt.Errorf("config: backend %q: warm lists model %q twice", name, m)
			}
			seenWarm[m] = true
		}
		if len(b.Warm) > 0 && !b.IsOpenAI() {
			return fmt.Errorf("config: backend %q: warm residency requires a llama.cpp router backend (dialect \"openai\"); other backends manage their own residency", name)
		}
	}
	// Engine groups (section 25.7): a group needs at least two
	// backends, every member must name its agent, and all members
	// must agree on the group's agent URL and token.
	groups := map[string][]string{}
	for _, name := range c.BackendNames() {
		b := c.Backends[name]
		if b.Group == "" {
			continue
		}
		if b.AgentURL == "" {
			return fmt.Errorf("config: backend %q: group %q requires agent_url", name, b.Group)
		}
		if b.AgentName == "" {
			return fmt.Errorf("config: backend %q: group %q requires agent_name", name, b.Group)
		}
		groups[b.Group] = append(groups[b.Group], name)
	}
	groupNames := make([]string, 0, len(groups))
	for g := range groups {
		groupNames = append(groupNames, g)
	}
	sort.Strings(groupNames)
	for _, g := range groupNames {
		members := groups[g]
		if len(members) == 1 {
			return fmt.Errorf("config: group %q has only one backend (%s); a group needs at least two", g, members[0])
		}
		first := c.Backends[members[0]]
		for _, m := range members[1:] {
			b := c.Backends[m]
			if b.AgentURL != first.AgentURL || b.AgentToken != first.AgentToken {
				return fmt.Errorf("config: group %q: backend %q agent_url/agent_token differ from backend %q; a group shares one agent", g, m, members[0])
			}
		}
	}
	if c.DefaultMode == "" {
		return fmt.Errorf("config: default_mode is required")
	}
	if _, ok := c.Modes[c.DefaultMode]; !ok {
		return fmt.Errorf("config: default_mode %q is not a defined mode", c.DefaultMode)
	}
	for name, m := range c.Modes {
		if _, ok := c.Backends[m.Default]; !ok {
			return fmt.Errorf("config: mode %q: default backend %q is not defined", name, m.Default)
		}
		for role, backend := range m.Roles {
			if _, ok := c.Backends[backend]; !ok {
				return fmt.Errorf("config: mode %q: role %q names undefined backend %q", name, role, backend)
			}
			if _, ok := c.Roles[role]; !ok {
				return fmt.Errorf("config: mode %q: role override %q is not a defined role", name, role)
			}
		}
		if m.TTL != "" {
			d, err := time.ParseDuration(m.TTL)
			if err != nil {
				return fmt.Errorf("config: mode %q: bad ttl %q: %w", name, m.TTL, err)
			}
			m.TTLDur = d
			c.Modes[name] = m
		}
		switch m.Policy {
		case "":
		case "auto":
			if m.PinDefaultModel {
				return fmt.Errorf("config: mode %q: policy \"auto\" cannot be combined with pin_default_model (the policy chooses the served model per request)", name)
			}
			if m.Auto != nil {
				a := m.Auto
				for _, role := range a.WakeForRoles {
					if _, ok := c.Roles[role]; !ok {
						return fmt.Errorf("config: mode %q: auto wake_for_roles names undefined role %q", name, role)
					}
				}
				if a.MinSavingPct < 0 || a.MinSavingPct > 100 {
					return fmt.Errorf("config: mode %q: auto min_saving_pct %d is outside 0-100", name, a.MinSavingPct)
				}
				if a.WakePenaltySec < 0 || a.ColdLoadPenaltySec < 0 || a.SwapPenaltySec < 0 {
					return fmt.Errorf("config: mode %q: auto penalties must not be negative", name)
				}
				if a.ClassifyShortTokens < 0 {
					return fmt.Errorf("config: mode %q: auto classify_short_tokens must not be negative", name)
				}
				if a.OutputPriorSamples < 0 || a.OutputPriorMinSamples < 0 {
					return fmt.Errorf("config: mode %q: auto output prior sample counts must not be negative", name)
				}
				if a.OutputPriorMinSamples > a.OutputPriorSamples {
					return fmt.Errorf("config: mode %q: auto output_prior_min_samples %d exceeds output_prior_samples %d", name, a.OutputPriorMinSamples, a.OutputPriorSamples)
				}
				if a.ResidencyCreditMinutes < 0 {
					return fmt.Errorf("config: mode %q: auto residency_credit_minutes must not be negative", name)
				}
				if a.FailureWindowSec < 0 || a.FailurePenaltySec < 0 {
					return fmt.Errorf("config: mode %q: auto failure_window_sec/failure_penalty_sec must not be negative", name)
				}
			}
		default:
			return fmt.Errorf("config: mode %q: policy %q is not \"auto\"", name, m.Policy)
		}
	}
	for role, target := range c.Roles {
		if target.Default == "" {
			return fmt.Errorf("config: role %q: default model is required", role)
		}
		for backend, model := range target.Overrides {
			if _, ok := c.Backends[backend]; !ok {
				return fmt.Errorf("config: role %q: override names undefined backend %q", role, backend)
			}
			if model == "" {
				return fmt.Errorf("config: role %q: override for backend %q: model is required", role, backend)
			}
		}
	}
	if c.Server.Listen == "" {
		c.Server.Listen = "0.0.0.0:11435"
	}
	if c.Server.StateFile == "" {
		c.Server.StateFile = "/data/mode.json"
	}
	c.WakeTimeoutDur = 150 * time.Second
	if c.Server.WakeTimeout != "" {
		d, err := time.ParseDuration(c.Server.WakeTimeout)
		if err != nil {
			return fmt.Errorf("config: server.wake_timeout %q: %w", c.Server.WakeTimeout, err)
		}
		c.WakeTimeoutDur = d
	}
	return nil
}
