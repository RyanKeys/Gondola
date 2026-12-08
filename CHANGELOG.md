# Changelog

All notable changes to gondola are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/), and versions match the
`version` constant in the code and the GitHub release tags.

## [Unreleased]

### Changed

- **Documentation — llama.cpp is the documented stack**: README,
  TUTORIAL, and `dispatcher.example.yaml` now present llama.cpp
  backends (router mode, `dialect: openai`) as the setup path,
  with fleet-convention model names (`qwen3-8b`, `qwen3-14b`,
  `qwen3-coder-30b`, `qwen3-4b-instruct`) in every example. The
  `ollama` dialect remains fully supported in code (section 23)
  and is documented as a mix-in alternative, no longer the
  presented default. Docs only — no code or behaviour change.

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
