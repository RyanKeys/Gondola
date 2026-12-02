# Changelog

All notable changes to gondola are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/), and versions match the
`version` constant in the code and the GitHub release tags.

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
