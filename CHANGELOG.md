# Changelog

All notable changes to gondola are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/), and versions match the
`version` constant in the code and the GitHub release tags.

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
