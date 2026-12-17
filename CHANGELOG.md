# Changelog

All notable changes to gondola are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/), and versions match the
`version` constant in the code and the GitHub release tags.

## [0.19.0] — 2026-12-17

### Added

- **Failure-aware auto routing** (SPEC §26.4): the auto scorer's
  expected-time formula gains a fifth term — `failure`. Gondola
  records per-backend routing failures (connect failures and
  upstream 5xx) in a sliding window; each failure inside the
  window adds a penalty that decays linearly to zero as it ages
  out, so a recently-failed backend is steered around and then
  gradually re-admitted as it recovers. Two new auto-policy
  knobs, `failure_window_sec` (default 90) and
  `failure_penalty_sec` (default 120), validated like the other
  penalty overrides; every candidate's `fail=` term and failure
  count print in the AUTO/SHADOW lines.
- **Auto decision metrics** (SPEC §33): `GET /metrics` returns
  bounded aggregates over the most recent 500 auto decisions —
  steering-agreement rate, steered count, average decision
  latency, per-backend chosen counts — plus the current decayed
  failure penalty, contributing failure count, and service-down
  observation for every configured backend. The ring records no
  request bodies and never influences routing; the endpoint is
  open like `/health`, not part of the `/admin/*` token surface.
- **Wake efficiency** (SPEC §32): wake attempts are throttled by
  a per-backend cooldown — a request that finds a backend still
  down within one wake timeout of the last completed attempt
  fails promptly instead of re-sending magic packets and
  re-blocking for the full timeout — and a backend with a recent
  upstream-5xx (service-down) observation is never magic-packeted
  at all, on either the on-demand or wake-ahead path, because the
  machine is already awake and only its service is unhealthy.
  Reachability probes use shared bounded HTTP clients.

### Changed

- **One shared output prior, one accounting**: candidates no
  longer price a request with their own backend+model output
  prior — per-backend histories are selection-biased (a backend
  that historically received short turns appeared to generate
  fewer tokens). All candidates, and §30 admission, now share
  the largest trusted p90 among the backend+model pairs that
  could serve the request, so scoring and admission can never
  disagree about a request's size. Routing reservations are
  atomic with live scoring: a routed request is visible to
  concurrent decisions (including while it waits for admission),
  and Gondola's own in-flight counts are refreshed on every
  signal snapshot, never served from the 10 s cache.

## [0.18.0] — 2026-12-10

### Added

- **Mode-exit release** (SPEC §29): switching modes now frees
  the machine that leaves. When a successful transition — an
  explicit set or a dev-TTL expiry — takes a llama.cpp router
  backend out of the active set, gondola unloads every model
  its router reports resident (`GET /models`, then
  `POST /models/unload` per model, API key carried), not just
  the warm set. "Active" is defined once and shared with §24:
  an ordinary mode's default plus its role assignments
  (on-call by prefix, pin, or alias is not active), and
  **every configured backend in a `policy: auto` mode**,
  because the §26 scorer can route to any of them and wake a
  sleeping one for the roles allowed to — so `auto` → `home`
  releases the gaming PC even though auto names only the
  always-on default. The switch only queues the release; an
  attempt runs immediately in its own goroutine and the 60s
  maintenance tick retries. Live traffic is never unloaded
  under: the §15.6 registry (queued admission waiters
  included) defers the release until the backend drains, a
  per-backend traffic gate closes the race around the check,
  and flipping back before the drain cancels it. An
  unreachable backend is skipped silently — gondola never
  wakes a machine to free it; a non-router backend gets one
  loud activity note per exit; grouped backends release like
  any other; startup releases nothing. Default on, with a
  per-backend `release_on_mode_exit: false` opt-out that
  survives console saves distinctly from absence. `RELEASE`
  log lines and `release` activity entries record each model,
  excluded from throughput and the §26.11 priors, and §24
  never re-warms a backend while it stays inactive. Warm
  eligibility follows the same active definition, so a warm
  list is now asserted in an auto mode too.

### Changed

- **Documentation — llama.cpp is the documented stack**: README,
  TUTORIAL, and `dispatcher.example.yaml` now present llama.cpp
  backends (router mode, `dialect: openai`) as the setup path,
  with fleet-convention model names (`qwen3-8b`, `qwen3-14b`,
  `qwen3-coder-30b`, `qwen3-4b-instruct`) in every example. The
  `ollama` dialect remains fully supported in code (section 23)
  and is documented as a mix-in alternative, no longer the
  presented default. Docs only — no code or behaviour change.

## [0.17.0] — 2026-12-07

### Added

- **Background output bounds** (SPEC §31): §30 decided who
  starts and in what order; nothing bounded how long a
  background generation may hold a backend — the same evening,
  one lane report generation ran 10,559 tokens (≈5.6 minutes)
  on the light backend's single slot while an interactive
  request queued behind it and died at its client's 300s
  timeout. Two mechanisms, both scoped to the background
  class (§30's declared classes; `X-Priority` reclasses a
  request for both, in both directions):
  - **Output clamp** (§31.1): a background request's output
    cap is rewritten before estimation and proxying — a cap
    above the ceiling is lowered to it, no cap has it
    inserted, a cap at or below stands. The ceiling is the
    new top-level `background_output_cap` (default 2048,
    ≈60s of generation on the light backend), with per-role
    overrides in `background_output_caps` (a role value of 0
    exempts the role; the operator grants exceptions in
    config, never a client header). Clamping happens before
    the §26 estimate, so scoring, admission, and the clamp
    price the same request; the fire is logged (`CLAMP ...`)
    and marked `clamped` in `GET /admin/now`. Interactive and
    normal requests are never clamped, and a clamped request
    is served by the model it named, its body differing in at
    most the cap field.
  - **Preempt-by-abort** (§31.2): when an interactive request
    has queued beyond `abort_wait_sec` (new top-level field,
    default 60) behind background work on a budgeted backend,
    Gondola aborts the one background generation whose release
    would admit the waiter — the longest-running qualifying
    one — by cancelling the Gondola-held child context every
    admitted request's upstream call now runs under (the
    backend sees an ordinary client disconnect). Guardrails:
    one abort per interactive wait, a per-backend cooldown
    equal to the threshold, interactive and normal generations
    are never candidates, and no abort fires when the release
    would not actually admit the waiter. The aborted client
    receives HTTP 499 with `{"error": "generation aborted
    for interactive priority"}` when nothing was written, or
    a truncated stream when generation had begun; the record
    is a 499 route entry labelled `aborted for interactive
    priority` with no response entry, so a killed generation's
    partial token count never enters the §26.11a output
    priors. An `ABORT ...` log line records the waiter's wait
    and the aborted generation's run.

### Fixed

- **`queue_aging_sec` survives console saves** (§31): the
  field lived in the config but not in the structured
  settings document, so saving settings from the console
  silently dropped it (back to the 300s default). It — and
  the new §31 fields — now round-trip through
  `/admin/settings`.

## [0.16.0] — 2026-12-07

### Added

- **Admission control and queue priority** (SPEC §30): a backend
  that declares `max_context` now has a token budget, and Gondola
  schedules against it instead of passing every request through
  to be killed by the backend's context pool — the 2026-12-07
  incident, where a 24k-token brain turn and a 42k-token coder
  turn were admitted together against a 65,536-token pool and
  both died mid-flight. A request's estimated size reuses the §26
  estimator plus the §26.11a measured output prior (the cap is a
  ceiling, never the reservation), so scoring and admission can
  never disagree about how big a request is. A request that does
  not fit the free budget waits in Gondola's queue and is admitted
  as in-flight work completes; a request larger than the whole
  budget is admitted alone when the backend empties — never
  rejected, never truncated. Backends without `max_context` are
  untouched, in every mode.
- **Queue priority** (§30): queued requests carry a class —
  `brain` interactive, `utility` and explicit named routes
  normal, `coder`/`heavy` background — overridable per request
  with the `X-Priority` header (consumed by Gondola, never
  forwarded upstream), with aging as the starvation guard: a
  waiter's effective class rises one step per `queue_aging_sec`
  waited (new top-level config field, default 300). Priority
  orders admission only; nothing preempts a generating request,
  moves a request to another backend, or substitutes a model. A
  queued request holds its client connection with no Gondola-side
  timeout; the client's own cancellation removes it from the
  queue at once. The in-flight registry (`GET /admin/now`, §15.6)
  entries gain `est_tokens`, `queue_position`, `priority_class`,
  and `effective_class`, so a waiting request's size, position,
  and class are visible while it waits.

### Fixed

- **Honest cancellation labels** (§30): a client that gives up
  waiting is no longer recorded as a backend failure. A
  cancellation while queued is a 499 route entry labelled
  `client canceled while queued` (its Ms is the wait, and it
  produces no response entry); a cancellation while generating is
  labelled `client canceled while generating` on its response
  entry (and on the route entry when the upstream call itself is
  aborted); and 502 `backend connect failed` is now recorded
  only for a genuine backend connection failure with the client
  still present. New tests cover the queued 499 record, both
  generating-cancellation paths, the preserved genuine 502, and
  unchanged completion labels; the admission, priority, and
  label suites pass repeatedly under `-race`.

## [0.15.1] — 2026-12-07

### Added

- **In-flight snapshot — `GET /admin/now`** (status-indication
  spec Part C; SPEC §15.6): the present tense the activity ring
  cannot give. A mutex-guarded in-flight registry tracks every
  routed request from proxy start (`queued`) through its first
  response byte (`generating`) to completion or client
  disconnect, and the new endpoint reports per request the
  model/role as requested, the served model, backend, state, and
  whole seconds in that state, plus the §26 estimator's token
  sizes. Observability only — no routing, estimation, or mode
  behaviour changes — and the registry is the one §30's admission
  queue will extend. New tests in `now_test.go` cover the
  lifecycle, the state clock, the endpoint shape and admin gate,
  and the proxy path end to end, including byte-exact
  pass-through of a named model.

## [0.15.0] — 2026-12-04

Numbered to follow §28's 0.14.0 (PR #10, still open when this
was built); the two branches are independent and this one is
based on 0.13.1's main.

### Added

- **Warm residency** (SPEC §24, adapted to llama.cpp
  routers): a backend can declare `warm: [model, …]` — exact
  router model names gondola keeps loaded so routed requests
  skip the cold load. A 60-second background loop reads each
  eligible backend's router `GET /models` and loads a missing
  warm model via `POST /models/load`, confirmed by readback;
  no tokens are ever generated by warm traffic. Eligibility
  follows the current mode (the mode's default or a
  role-assigned backend; ignored and on-call backends are
  never warmed), warming never wakes a sleeping backend and
  never unloads anything, and a warm assertion skips a
  backend with in-flight requests or one that just served a
  different model, so a load never evicts a working model on
  a single-slot router. Grouped backends are warmed only
  when they are their group's resident — warm never triggers
  a swap. A backend that turns out not to be a router is
  marked unsupported (an activity notice at most once an
  hour) and skipped. Per-backend warm state — resident,
  last asserted, last error — is exposed in
  `/admin/settings`; warm traffic stays out of the activity
  feed and throughput stats. `warm` on a non-router backend
  is a config error. Reference-fleet starting sets: Anton
  `warm: [qwen3-8b]`, JARVIS `warm: [qwen3-14b]`.

## [0.14.0] — 2026-12-03

### Added

- **§28 serving parameters — gondola-managed llama.cpp router
  settings.** A router backend may declare a `serving` block:
  the per-model spawn parameters gondola desires (`ctx-size`,
  `n-cpu-moe`, `cache-type-k`/`v`, `n-gpu-layers`, `parallel`
  — a closed set, validated loudly), a tier, the host's preset
  path, and an `expected_min_ctx` floor. Gondola renders the
  backend's complete presets.ini from config and applies it
  only on the explicit `POST /admin/serving/apply` — never on
  a settings save. Tier `auto` writes through the backend's
  §25 agent channel (the agent gains a token-authed
  `POST /preset`), reloads the router, drains and unloads
  changed models, and verifies the respawn's arguments,
  rolling back to the previous preset on any mismatch; tier
  `manual` stages the preset and the exact relaunch line for
  the operator and flips to verified when the staged values
  are observed live. `POST /admin/serving/revert` restores the
  pre-apply desired state. Always on: gondola polls each
  router's model list for loaded state, spawn arguments, and
  train context, parses `n_ctx` out of context-overflow 400
  bodies on the proxy path, and surfaces drift in `/health`,
  the new console Serving section, and `SERVING-*` activity
  lines. Motivated by the 2026-12-03 Hermes queue outage: a
  router spawning stock instances served coder at n_ctx 4096
  against ~24,800-token requests, invisibly to gondola.

## [0.13.2] — 2026-12-06

### Fixed

- **§26.11a measured output priors**: the auto scorer no longer
  takes a request's `max_tokens` / `num_predict` cap as the
  expected output (a ~34,000-token cap scored as a ~21-minute
  generation, and the queue term multiplied the fantasy). The
  expected output per backend+model now comes from the activity
  ring: the p90 of `eval_count` over the last 50 completed
  responses, trusted once 5 samples exist; the request cap is
  only a ceiling, and the previous cap/512-token fallbacks stand
  when no prior is trusted. New policy fields
  `output_prior_samples` and `output_prior_min_samples`
  (defaults 50/5).
- **§26.11b openai residency credit**: openai-dialect backends
  (the llama.cpp routers) have no `/api/ps`, so both fleet
  backends paid the 30 s cold-load penalty on every auto
  decision even with the model hot. A backend that is up and
  whose most recent completed response served its configured
  default model within `residency_credit_minutes` (new field,
  default 60) is now credited resident and scores `ColdSec` 0.
  The grouped-backend and ollama residency paths are unchanged.
## [0.13.1] — 2026-12-02

### Fixed

- **§27 short-simple exemption**: `hard:short-simple` no longer
  fires when the latest user message carries reasoning signals
  (the scored fallback's reasoning-keyword set). A short ask for
  analysis, a comparison, or a plan — e.g. "compare the
  tradeoffs of solar versus wind…" — now goes to the scored
  fallback instead of being classified `utility` on length
  alone. Messages with no reasoning signals are unchanged. The
  CLASSIFY line's features gain `reason=N`, the reasoning-keyword
  hit count that decided the path.

## [0.13.0] — 2026-12-02

### Added

- **Model auto-selection, Phase 1** (SPEC §27): in a
  `policy: auto` mode, a request that names no model and no role
  (`model` absent, empty, or `"auto"`) is now classified into a
  role class — `utility`, `brain`, or `coder` — and the chosen
  class feeds the §26 scorer, which picks the machine.
  Classification is deterministic and adds no latency: hard
  rules in order (tool payloads floor at `brain`, and go to
  `coder` on code-editing signals; code fences, diffs, stack
  traces, or code-dominant messages go to `coder`; context fit
  escalates to a class whose models can hold the prompt; short
  and simple goes to `utility`), then a scored fallback whose
  ties resolve to `brain`. Every verdict logs a `CLASSIFY` line
  with its deciding features, and the activity entry records the
  class and rule. The `X-Min-Class` header lets a caller floor
  the class (`brain`/`coder`; `heavy` accepted as the coder
  alias) — classification may land at or above the floor, never
  below. The auto policy block gains `classify_short_tokens`
  (default 120). The Phase 2 classifier assist (§27.5) is
  specced but not built.
- **Response-completion activity entries** (SPEC §27.9): every
  routed request that receives a response gains a paired
  `response` entry in the console's activity feed when the
  response finishes — backend, model, status, total elapsed
  time, and token counts where the backend reported them
  (streamed responses without usage report the chunk count
  instead). Recorded after delivery completes; the response
  itself is never delayed or altered.

### Guardrails kept

- Classification never touches a request that names a model or
  a role, never fires under an `X-Backend` pin, and never fires
  outside an auto mode — in a non-auto mode, `"auto"` is still
  an ordinary model name, passed through as before. Named,
  role, and pinned routing is byte-identical to 0.12.0.

## [0.12.0] — 2026-12-02

### Added

- **Auto routing goes live** (SPEC §26.10): when the CURRENT mode
  declares `policy: auto`, the policy steers. Role and model-less
  requests are routed to the backend the §26 scorer picks —
  evaluated on the request path from the same observable signals —
  serving that backend's role model or default. The mode's
  `default` is the anti-flap incumbent: a challenger must beat it
  by `min_saving_pct` or the default serves. Steered routes log an
  `AUTO` line with the same candidate/score/factor detail as
  `SHADOW` and record the auto reason on the activity entry.
  Enabled at the operator's explicit order; the §26.7 shadow
  grading gate was waived by the operator.

### Guardrails kept, exactly as scored in shadow

- Explicit-model requests are never substituted: the policy
  chooses only among backends with observable evidence for the
  exact model, and otherwise the normal route stands. `X-Backend`
  pins are never steered. Light roles never wake a down backend,
  and the mode's own `wake` switch still gates all waking. The
  fit ceiling uses observed `size_vram` only. Steering into a
  grouped backend goes through the §25 swap; a failed swap is the
  existing loud 502 with no fallback. When the policy has no
  eligible candidate, the request takes the mode's normal route.
  Non-auto modes route byte-identically to 0.11.0, with SHADOW
  logging unchanged.

### Changed

- The modes/settings view summarises a `policy: auto` mode as
  routing per request by policy, naming its default as the
  fallback/incumbent only — never as the backend all traffic is
  assigned to. `policy: auto` combined with `pin_default_model`
  is now a config error (the policy chooses the served model per
  request).

## [0.11.0] — 2026-12-02

### Added

- **Auto routing, shadow mode** (SPEC §26): a mode can declare
  `policy: auto` with an `auto` block (`wake_for_roles`,
  `min_saving_pct`, `allow_spill`, penalty overrides), and
  backends can declare `vram_gb` and `tier`. When such a mode
  exists, every routed request is also scored by the policy —
  from residency (`/api/ps`), in-flight counts, measured
  throughput, reachability, and engine-group residency — and the
  would-be choice is logged as a `SHADOW` line with every score
  term and the top factor, plus a `shadow` field on the activity
  entry. Routing is unchanged: shadow evaluation runs off the
  response path and never steers a request. Enabling the policy
  is a separate decision, gated on grading the shadow log.

## [0.10.0] — 2026-11-29

### Added

- **Engine groups** (SPEC §25): backends can declare a shared
  `group` when they share one physical GPU. Before routing to a
  grouped backend that is not the group's resident engine, gondola
  asks the group's agent to switch (`POST /switch`), waits for it
  to report ready, and only then routes; a grouped request holds
  the group lock for its whole duration so an in-flight generation
  is never swapped out from under. A failed switch fails the
  request loudly (502, `SWAP-FAIL` log line) and the next request
  retries — never a silent fallback to the other engine. Group
  residency and the last swap result are exposed in
  `/admin/settings`. First fleet use: Anton's coder role moves to
  a llama.cpp backend that swaps against Ollama on the 8 GB card.

## [0.9.0] — 2026-11-23

### Added

- **OpenAI-dialect backends** (SPEC §23): a backend can now declare
  `dialect: openai`, letting gondola route to OpenAI-compatible servers
  (not just Ollama) — `/v1/chat/completions` is proxied to them, other
  paths fail loudly instead of being silently mishandled, readiness is
  probed per dialect, and throughput reporting uses the server's own
  timing counters when it provides them.
- `DESIGN.md` — the invariants, threat model, and accepted tradeoffs,
  written for reviewers and contributors.
- `AGENTS.md` — working rules for automated contributors.

## [0.5.0] — 2026-11-22

### Added

- **Apply settings from the web console** (SPEC §17): when a settings
  save leaves the running configuration behind, the console shows a
  restart-pending banner and can restart gondola in place; the active
  mode is preserved across the restart, and an unloadable saved config
  is refused before restarting.

## Earlier versions

Releases up to 0.4.3 — including the first prebuilt Linux amd64/arm64
binaries — are on the
[releases page](https://github.com/RyanKeys/Gondola/releases).
