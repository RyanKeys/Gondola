# gondola — Specification v0.1 

A mode-aware routing proxy for multiple local inference machines, written in Go as a
single static binary. A client points at one endpoint; the dispatcher decides,
per request, which PC/GPU serves it — waking that machine over Wake-on-LAN
when the active mode allows it.

This spec supersedes the running Python prototype (dispatcher v1.3).
The prototype's routing semantics are proven in production on a live fleet;
this spec keeps those semantics, generalizes modes from four hard-coded names
into configuration, and re-implements in Go for distribution (one binary, no
runtime, runs comfortably on a Raspberry Pi).

**Reading note (2026-12-17).** Sections are numbered in the order
features were specified, and the early ones describe the v1 design,
in which backends were Ollama only. That is no longer true: since
§23 the dispatcher is engine-agnostic — a backend is any engine
speaking a supported dialect (`ollama` or `openai`) — and later
sections supersede the early ones wherever they disagree. Fleet
examples inside dated sections (an engine, a machine, a measured
number) are the record of the deployment at that section's date,
not a statement about the current fleet.

---

## 1. Purpose and scope

### 1.1 Problem

Homelabs commonly have two classes of machine:

- an always-on, power-efficient box with a small GPU — right for a small
  operator model, wrong for heavy work;
- a powerful machine (often a gaming PC) that should sleep most of the day.

Neither an inference engine nor its clients can express "use this machine
when I'm home, that machine when I'm away, and never wake the gaming PC
during a benchmark." The dispatcher holds that policy in one place: the
**mode**.

### 1.2 v1 scope

- Backends are **Ollama instances** (native `/api/*` plus the
  OpenAI-compatible `/v1/*` surface Ollama itself exposes). The backend is
  reached through a narrow internal interface (§5.4) so a non-Ollama backend
  can be added later without touching routing; v1 ships Ollama only.
- Two or more backends; exactly one active mode at a time.
- Streaming passthrough for generation endpoints.
- Wake-on-LAN for backends that declare a MAC address.

### 1.3 Non-goals (v1)

- Load balancing or round-robin between backends.
- Putting a backend to sleep (the OS idle timer does that; the dispatcher
  only wakes).
- Model downloads or management (pull/delete stay with the engine directly).
- Multi-user auth on the proxy surface (see §10 for the admin surface).
- A web UI. Mode switching is API/CLI only in v1.

---

## 2. Concepts

**Backend** — one PC/GPU running an inference engine that speaks a
supported dialect (§23). Declared in config with a name, a
base URL, an optional Wake-on-LAN MAC, a default model, and optional
model-family prefixes that pin matching requests to it.

**Mode** — a named routing policy. A mode assigns, for each class of
request, which backend is invoked, whether waking a sleeping backend is
allowed, and optionally a time-to-live after which the dispatcher falls
back to the configured default mode. Modes are **defined in configuration**,
not hard-coded; §4.3 ships the four starter modes the prototype proved
(home / away / test / dev) as ordinary config.

**Role** — a stable name for a job (`brain`, `heavy`, `coder`, `utility`)
that resolves to a concrete model in config. Clients may ask for a role
instead of a model; the mode then decides which backend serves that role.

**Request classes** (evaluated in §6 order): role requests, header-forced
requests, model-family requests, and everything else (mode default).

---

## 3. Architecture

- One Go binary (`gondola`), `net/http` reverse proxy; no
  external services, no database.
- State: the active mode + when it was set, in a small JSON file on disk
  (path configurable). Everything else is config, loaded at start; mode
  definitions are re-read on mode switch.
- Concurrency: request handling is fully concurrent; wake attempts per
  backend are coalesced behind a per-backend lock so 20 simultaneous
  requests send one magic packet sequence, not 20.
- The binary runs the same under systemd, Docker, or bare on Linux/macOS.
  Host networking (or equivalent) is required for WoL broadcasts.

---

## 4. Configuration

YAML file (`--config`, default `./dispatcher.yaml`), with environment
variables overriding individual fields (prefix `DISPATCHER_`). Secrets are
never part of config examples.

### 4.1 Backends

```yaml
backends:
  primary:                       # the always-on machine
    url: http://192.168.1.10:11434
    default_model: qwen3.5:9b
    model_prefixes: [qwen2.5-coder]     # families pinned to this backend
  secondary:                     # the wakeable machine
    url: http://192.168.1.20:11434
    mac: "AA:BB:CC:DD:EE:FF"            # enables Wake-on-LAN
    wol_broadcasts: [192.168.1.255, 255.255.255.255]
    default_model: qwen3:14b
    model_prefixes: [qwen3:14b]
```

### 4.2 Roles

```yaml
roles:
  brain:   hf.co/deepreinforce-ai/Ornith-1.0-9B-GGUF:Q4_K_M
  heavy:   qwen3.6:35b-a3b
  coder:   qwen3-coder:30b
  utility: qwen3.5:4b
```

A role's value is normally a single model name. It may instead be a
mapping with a `default` model and per-backend `overrides`, for fleets
where the best model for a job differs by machine:

```yaml
roles:
  heavy:
    default: qwen3.6:35b-a3b
    overrides:
      secondary: hf.co/deepreinforce-ai/Ornith-1.0-35B-GGUF:Q4_K_M
```

Resolution (§6) picks the serving backend first (the mode's assignment);
the served model is then that backend's override when one is set, else
the role's default. Validation rejects a mapping with no default, an
override naming an undefined backend, and an empty override model. The
scalar form is exactly equivalent to a mapping with only a default, so
existing configurations behave unchanged.

### 4.3 Modes

A mode assigns backends per request class. `default` is required; `roles`
may override individual roles; `wake` gates WoL for the whole mode;
`pin_default_model` rewrites any model to the chosen backend's default
(the benchmark-isolation behaviour); `ttl` auto-returns to the default
mode on expiry.

```yaml
default_mode: home
modes:
  home:
    default: primary
    wake: false
  away:
    default: secondary
    wake: true
  test:
    default: primary
    wake: false
    pin_default_model: true
  dev:
    default: secondary
    wake: true
    ttl: 8h
    roles:
      brain: primary        # example: keep the operator brain on the
                            # always-on box even while devving
```

Mode names are arbitrary strings from config. Switching to an undefined
mode is an error (§7.2). This is the generalization over the prototype:
the prototype's four modes become starter config, and a user with three
machines or different habits defines their own (e.g. `guest`, `night`,
`render`).

### 4.4 Server

```yaml
server:
  listen: 0.0.0.0:11435
  state_file: /data/mode.json
  wake_timeout: 150s          # how long to wait for a woken backend
  admin_token: ""             # optional; see §10
```

---

## 5. Backend behaviour

### 5.1 Reachability

A backend is "up" when `GET /api/version` returns 200 (2 s timeout). Health
checks never wake a backend.

### 5.2 Wake-on-LAN

When a request routes to a backend that is down, has a MAC configured, and
the active mode has `wake: true`: send the magic packet to each configured
broadcast address, then poll reachability every 5 s (re-sending the packet
every ~30 s) until `wake_timeout`. If the backend never comes up, the
request fails with 502 (§8). If the mode has `wake: false`, a down backend
fails immediately with 502 — the dispatcher must never wake a machine the
mode says to leave alone. Repeat attempts are throttled by the per-backend
wake cooldown, and a backend known to be up with a down service is not
magic-packeted at all (§32).

### 5.3 Model inventory

`GET /api/tags` is answered by merging the tag lists of all *reachable*
backends, without waking any. Per-backend duplicates are kept distinct by
backend name in a dispatcher-specific field; the Ollama-shaped `models`
array is the union.

### 5.4 Backend interface (internal)

Routing talks to backends through a small Go interface — base URL,
reachability, tag list, and a proxied request — so a non-Ollama
backend is an adapter, not a rewrite. v1 shipped the Ollama adapter
only; §23 added the openai adapter, and backends are engine-agnostic
since.

---

## 6. Routing algorithm

For each proxied request, in order:

1. **Parse** the requested model from the JSON body (absent is allowed).
2. **Role**: if the model equals a configured role name, the backend is
   the mode's `roles` override for that role if set, else the mode
   default; the served model is the role's per-backend override for
   that backend (§4.2) if set, else the role's default model.
3. **Header**: `X-Backend: <name>` forces that backend (unknown name →
   400). The header is stripped before proxying.
4. **Family pin**: if the model matches a backend's `model_prefixes`, that
   backend serves it.
5. **Mode default**: otherwise the mode's `default` backend serves it.
6. **Served model** is then determined by the rewrite rules (§6.1), the
   backend is woken if required and allowed (§5.2), and the request is
   proxied with streaming.

### 6.1 The pass-through rule (hard requirement)

An explicitly named model is proxied **unchanged**. If the chosen backend
does not have it, the backend's 404 is returned to the client as-is. The
dispatcher never silently substitutes a different model.

Only four rewrites exist, and each is logged with requested → served:

- a role name → the role's model;
- a bare backend name as the model (`primary`, `secondary`) → that
  backend's default model;
- a model-less request → the chosen backend's default model;
- `pin_default_model` modes → the chosen backend's default model.

Rationale, from production: the Python prototype's first version rewrote
any unrecognized model to the backend default, which silently invalidated
a week of two-model benchmark trials — both arms were served by the same
default model. This rule is the project's founding lesson and is covered
by tests (§11) that may not be weakened.

---

## 7. API surface

### 7.1 Proxy endpoints (to the routed backend)

- `POST /api/chat`, `POST /api/generate`, `POST /api/show`, `GET /api/ps`
- `POST /v1/chat/completions`
- `GET /api/tags` — merged, per §5.3 (dispatcher-answered)
- `GET /v1/models` — dispatcher-answered: both backends' default models,
  all backend names (aliases), and all role names
- `GET /api/version` — dispatcher-answered: `{version, mode}`

### 7.2 Admin endpoints (dispatcher-answered)

- `GET /health` → `{ok, mode, backends: {<name>: up|down}}`
- `GET /metrics` → bounded auto-decision aggregates and current
  per-backend failure penalties (section 33)
- `GET /mode` → `{mode}` plus `expires_in_s` when the mode has a TTL
- `POST /mode` with `{"mode": "<name>"}` → sets and persists the mode.
  Unknown name → 400 with the list of configured modes.
- `GET /modes` → all configured modes with their assignments (the
  "which PC/GPU does each mode invoke" view).

### 7.3 CLI

The same binary doubles as the admin client:

```bash
gondola serve [--config dispatcher.yaml]
gondola mode            # show active mode
gondola mode dev        # switch
gondola modes           # table of modes → backends
gondola health
```

---

## 8. Failure behaviour

| Condition | Result |
|---|---|
| Routed backend down, mode forbids wake | 502, log line naming mode + backend |
| Wake attempted, backend still down at timeout | 502 after `wake_timeout` |
| Backend lacks the named model | Backend's 404, passed through untouched |
| Mode state file missing/corrupt | Start in `default_mode`, log a warning |
| Active mode's TTL expired | Atomically return to `default_mode` (checked per request) |
| Config invalid at startup | Exit non-zero with the offending field; never start half-configured |
| Upstream dies mid-stream | Stream terminates; log line with bytes served |

---

## 9. Logging

One line per request on stdout: time, mode, requested model, served model
(when different), backend, path, upstream status, time-to-first-byte.
Plus event lines: `MODE set`, `REWRITE`, `WAKE`, `ROUTE ... FAILED`.
Plain text by default; `--log-format json` for structured logs. No request
bodies are ever logged.

---

## 10. Security posture

The dispatcher is a LAN tool: the proxy surface has no auth in v1
and the docs must say plainly to bind it to trusted networks only, exactly
as the backends themselves are deployed. The admin surface (`POST /mode`) accepts an
optional `admin_token` (Bearer) when configured; the spec recommends
setting one whenever the listen address leaves the loopback. Mode changes
and token failures are logged.

---

## 11. Testing requirements

- **Routing matrix (unit)**: table-driven tests over mode × request class
  × header × family, asserting backend + served model — including every
  §6.1 pass-through case. A test that permits silent substitution fails
  the suite by design.
- **Mode lifecycle (unit)**: TTL expiry, corrupt state file, unknown mode
  rejection, per-role overrides.
- **Integration**: two fake Ollama backends (`httptest` servers) — one
  that 404s unknown models — verifying passthrough of the 404, streaming,
  tag merging without wake, and the wake-forbidden 502.
- **Config (unit)**: invalid configs fail startup with the field named.

---

## 12. Migration from the Python prototype

Same port, same endpoints, same four starter modes, same log vocabulary,
so existing clients (an agent pointing at `127.0.0.1:11435`) switch
by swapping the binary/container. Fleet-specific values (IPs, MAC, model
names) move from environment variables into `dispatcher.yaml`; the file
for the reference fleet is generated from the live v1.3 settings at cutover.

---

## 13. Decisions — resolved 2026-11-21

1. **Config**: YAML file primary, as specced in §4. (PoC: file + CLI
   flags; env field overrides deferred.)
2. **Starter modes**: home/away/test/dev ship as the example config;
   modes are fully user-definable, as specced in §4.3.
3. **Admin token**: optional; recommended whenever bound beyond loopback.
4. **Project name**: `gondola` — Go-Orchestrated Node Dispatch Over
   Local Area (final pick, 2026-11-22, after the working names
   `ollama-dispatcher` and `frog`).
5. **Adapters**: backend interface in v1, Ollama adapter only;
   llama.cpp/vLLM adapters deferred. A PAIR endpoint is an
   Ollama-shaped backend and can sit behind the dispatcher unchanged.

Addendum (same day, after NVIDIA PAIR research): PAIR (NVIDIA's Personal
AI Router, Go, v1.0) already does discovery and eligibility routing
across engines, but has no mode policy — no wake permissions, no
benchmark pinning, no roles. This project is therefore positioned as the
**mode/policy layer**, complementary to PAIR rather than competing with
it. Live model-availability checks and discovery (ideas surfaced via
parallel research) are future work, not v1.

---

## 14. Discovery — `gondola discover` (specified 2026-11-22; not yet built)

Status: specified at the owner's direction — spec first, build after. Not
part of v1 as shipped. This section takes up the discovery thread the §13
addendum deferred.

### 14.1 Purpose

Writing `dispatcher.yaml` by hand — backend URLs, Wake-on-LAN MACs,
broadcast addresses — is the main barrier to adopting gondola. Discovery
removes it: one command inventories the Ollama backends on the operator's
own LAN and drafts the config. The operator names machines and confirms
roles; discovery does the tedious 90%.

### 14.2 Command surface

```text
gondola discover [--timeout 300ms] [--port 11434] [--json]
gondola discover --write-config dispatcher.yaml [--force]
```

Default behaviour is report-only: nothing is written, nothing is changed.
`--write-config` writes a starter config to the given path and refuses to
overwrite an existing file unless `--force` is passed.

### 14.3 Scan scope — hard limits

- Only subnets directly attached to the host's up, non-loopback
  interfaces are scanned. Discovery never probes beyond the local
  network, and never the internet.
- Only the Ollama port is probed (default 11434, overridable with
  `--port`).
- Probing is concurrent with a bounded worker pool (default 64) and a
  short per-host dial timeout (default 300ms), so a /24 sweep completes
  in seconds and stays gentle on the LAN.

### 14.4 What it collects — from Ollama's own API, read-only

For each host that answers:

- reachability and probe latency;
- `GET /api/version` — the backend's Ollama version;
- `GET /api/tags` — installed models with sizes, parameter counts, and
  quantizations;
- `GET /api/ps` — currently loaded models and their VRAM footprint
  (`size_vram`);
- the host's MAC address, read from the OS neighbour (ARP) table after
  probing — the Wake-on-LAN input nobody knows by heart. If no neighbour
  entry exists (e.g. the backend sits across a VLAN), the field is
  omitted and the report says why;
- a hostname via reverse DNS / mDNS where the resolver provides one
  (best-effort; may be empty);
- the subnet broadcast address, computed from the interface netmask, for
  `wol_broadcasts`.

Discovery is strictly read-only against the network: it sends no
Wake-on-LAN packets, no POSTs, and never causes a model to load. It is a
CLI tool only — v1 adds no `/discover` endpoint to the proxy surface, so
the unauthenticated API surface (§10) is unchanged.

### 14.5 What it cannot know

Ollama's API exposes no host hardware: no GPU model, no total VRAM, no
CPU or RAM. Discovery therefore never invents hardware facts. Generated
configs use placeholder backend names (`backend-1`, `backend-2`, or the
discovered hostname when one resolves) and leave hardware description to
the operator.

### 14.6 Generated config rules

- One backend block per discovered host: `url`, `wol_mac` (when found),
  `wol_broadcasts` (computed per subnet).
- Each backend's `default_model` is set to its smallest installed model
  and marked with a `# guessed by discover — review` comment.
- Roles are emitted as a commented template (brain / heavy / coder /
  utility), never guessed: role quality is a judgement call, and a
  wrong-but-confident role map is worse than none.
- The file header states it was generated by `gondola discover`, when,
  and that it must be reviewed before use.
- Modes are emitted as the four starter modes from §4.3, pointing at the
  first discovered backend, ready to be edited.

### 14.7 Report and exit behaviour

The human report is a table: address, name, version, model count,
largest model, loaded models, MAC. `--json` emits the same data for
tooling. Exit code is 0 when at least one backend is found, 1 when none
is — with a hint listing the subnets that were scanned and the port that
was probed, so an empty result explains itself.

### 14.8 Testing requirements

- Subnet mathematics: broadcast computation and host enumeration,
  including /31 and /32 edge cases.
- Neighbour-table parsing against fixtures (Linux `/proc/net/arp`,
  macOS `arp -a` output).
- Config generation from fixture scan results, checked against a golden
  file.
- The read-only guarantee: a test backend that fails the test if any
  non-GET request arrives during a scan.

## 15. Web UI

Status: shipped in 0.3.0 (2026-11-22), after the owner's review of
this section and the code's technical summary.

### 15.1 Surface

- `GET /ui` — one embedded HTML page: current mode and mode switching,
  backend health, the recent-activity table, and the config editor.
- `GET /admin/activity` — the activity ring as JSON, newest first.
- `GET /admin/now` — the in-flight snapshot as JSON (see 15.6).
- `GET /admin/config` — the config file's text (see 15.3).
- `PUT /admin/config` — replace the config file's text (see 15.3).
- Mode switching from the page uses the existing `POST /mode` (§7).

### 15.2 Activity

Every proxied request records an entry (mode, requested model, served
model, backend, path, status, time-to-first-byte, whether a rewrite
applied), as do mode changes and config saves. The log is an in-memory
ring holding the most recent 300 entries: it is a live view of what the
dispatcher just delegated, not an audit trail, and it resets on
restart. The stdout log vocabulary (§11) is unchanged.

### 15.3 Config editing

- The editor works on the file the running instance was started with
  (`serve --config`). A save validates the new text through the real
  config loader first; invalid text is rejected with the loader's
  error and the file on disk is untouched. A valid save keeps the
  previous file as `<config>.bak` and replaces the file atomically.
- Config is loaded at startup (§8), so a saved config takes effect on
  restart; the API says so (`restart_required: true`) and the page
  repeats it. There is no hot reload.
- The admin token is the one secret a config can hold. `GET` replaces
  its value with `__REDACTED__`; `PUT` substitutes the running token
  back when the placeholder survives the round trip, so editing can
  neither leak nor clobber it. Typing a different value rotates the
  token, effective on restart like everything else.

### 15.4 Authentication

The `/ui` page shell is served openly, like `/health`. Every data
endpoint behind it (`/admin/*`, and `POST /mode` as before) follows
the §10 admin rule: open when no admin token is configured,
Bearer-token-gated when one is. The page asks for the token on a 401
and keeps it in `sessionStorage` only.

### 15.5 Tests

`webui_test.go` covers the ring's wrap and ordering, the admin gate
open and closed, token redaction on GET, rejection of an invalid save
(file and backup untouched), and a valid save's token round trip and
`.bak` backup.

### 15.6 In-flight snapshot — `GET /admin/now`

Status: shipped in 0.15.1 (2026-12-07), as Part C of the
status-indication spec (2026-12-07).

The activity ring is history; this endpoint is the present tense.
The proxy keeps a small mutex-guarded in-flight registry: an entry
is added when a routed request starts, marked `generating` at the
response's first byte, and removed when the request completes or
the client disconnects. A request is `queued` from the moment
Gondola has committed to a backend until the first byte returns —
wake waits, engine swaps, and backend-side queuing all live in
that window.

`GET /admin/now` returns `{"inflight": [...]}`, oldest first, one
object per in-flight request: `requested` (the model as asked),
`role` (when the request routed as a role), `served`, `backend`,
`path`, `mode`, `state` (`queued` / `generating`),
`seconds_in_state` (whole seconds in the current state; the clock
restarts at the queued→generating transition), and the section 26
estimator's `est_input_tokens` / `est_output_tokens`. The registry
is in-memory like the ring — a live view, not an audit trail — and
follows the §10 admin rule via the same gate as `/admin/activity`.

Nothing in the registry feeds back into routing or estimation,
and a named model is observed exactly as asked — never
substituted, never reordered. Its one behavioural reader is
section 29, which reads the per-backend count (queued and
generating alike) as the drain guard before unloading a backend
a mode change took out of service.
The section 30 admission queue extends this registry rather than
inventing a second one.

`now_test.go` covers the registry lifecycle and state transitions,
the seconds-in-state clock (monotonic within a state, restarting
at the transition), the endpoint's response shape and admin gate,
and the proxy path end to end: queued before the first byte,
generating after it, removal on completion and on client
disconnect, with a named model's response delivered byte for
byte.

## 16. Structured settings

Status: specified 2026-11-22 at the owner's direction and approved the
same day. Supersedes the raw config editor's placement in section
15.3: the console changes settings through structured controls, never
by editing config text as the primary path.

### 16.1 Principle

The config file is the dispatcher's source of truth, but the console
treats it as data, not text. Every change is a typed field edit,
validated through the real config loader before it reaches disk.
Hand-editing the file on the host remains the operator's escape
hatch.

### 16.2 Surface

- `GET /admin/settings` — the saved config as structured JSON
  (backends, roles, modes, default mode, server settings minus the
  token), plus, per backend, the model names that backend currently
  serves (live from its /api/tags, best-effort) to populate pickers.
- `PUT /admin/settings` — replace the saved config with a structured
  document of the same shape, plus a `renames` map (section 16.4).
  The server builds a Config from it, validates it through the same
  loader path as startup, and only then writes.
- The raw editor (GET/PUT /admin/config, section 15.3) stays, but
  leaves the main console: it moves behind an Advanced section at the
  bottom of the page, collapsed by default, revealed only by an
  explicit click, and headed with a warning that structured settings
  are the supported path. Its validation, .bak, and restart semantics
  are unchanged.

### 16.3 What the console can change

- Backends: rename; URL; default model (picker from that backend's
  live models, free text allowed); MAC; WoL broadcasts; model
  prefixes.
- Roles: default model; per-backend override models.
- Modes: default backend (picker); wake; pin-default-model; TTL;
  per-role backend assignments (pickers).
- Fleet: default mode (picker); server wake timeout.
- The admin token is not a settings field — it stays settable only in
  the file itself, so the console can never lock anyone out of it. A
  settings save always preserves the token currently on disk.

### 16.4 Rename

Renaming a backend rewrites every reference in the same save: the
backends key, every mode's default, every mode's role assignments,
and every role's per-backend overrides. The new name must be
non-empty, use only letters, digits, dashes, and underscores, and
collide with no existing backend or role name. A rename is a breaking
change for anything addressing the old name (bare-alias model
requests, X-Backend headers) and, like all settings, applies on
restart.

### 16.5 Saving

Same guarantees as section 15.3: validate first, and an invalid
change writes nothing; the previous file is kept as .bak; the replace
is atomic where the filesystem allows it — when the config is a
single-file bind mount (a common Docker shape) renaming over it is
impossible, so the writer falls back to replacing the contents in
place (the content was validated before the write, and the .bak is
the recovery path); the response reports restart_required. One difference: the
server renders the file as canonical YAML from the structured
document, so comments in a hand-maintained file do not survive a
console save (the .bak preserves them).

### 16.6 Tests

Rename rewrites all references and rejects collisions; a settings
round trip (GET then PUT unchanged) reproduces an equivalent config
with the on-disk token preserved; an invalid settings document is
rejected with the file untouched; mode classification and summaries
match the routing rules.

### 16.7 Say what each mode does

The console derives, from the config alone, what every mode means for
every device, and shows it wherever a mode is displayed or edited:

- Per-device classification in a mode: **Default** (serves all
  traffic the mode does not assign elsewhere), **Role-assigned**
  (serves the named roles, listed), **On-call** (not assigned, but
  reachable when a request names one of its model families or a
  header asks for it; the display states whether this mode would wake
  it if asleep), **Ignored** (not assigned and no family pins reach
  it; this mode will not use the device).
- A one-line summary per mode, generated server-side from its actual
  assignments, including pin and TTL behaviour where set.
- A role table per mode: each role, the device that serves it, and
  the model it resolves to there (per-backend overrides applied).
- In the settings editor, a device no mode references at all is
  flagged "unused by every mode".

The classification is computed server-side from the config and served
with the settings and modes payloads, so every client states the same
truth; the page never re-derives routing logic in JavaScript.

## 17. Applying saved settings

The console edits the saved config; the running dispatcher serves the
config it started with. This section closes that gap.

### 17.1 Restart-pending detection

The server fingerprints a config as the SHA-256 of the canonical JSON
of its settings document (section 16) plus the admin token. Canonical
JSON makes the fingerprint immune to file formatting: only a real
change — a model, a mode, a rename, a token rotation — can differ.
`GET /admin/settings` reports `restart_pending`, true when the saved
config's fingerprint differs from the running config's.

### 17.2 Restart endpoint

`POST /admin/restart` (admin-gated, section 10) applies the saved
config:

1. The saved config is loaded through the real loader. If it does not
   load, the endpoint answers 400 and nothing happens — a config that
   would fail at startup can never take the dispatcher down.
2. Otherwise it answers 200 and, after a brief delay to let the
   response reach the client, re-executes the process in place:
   `syscall.Exec` with the same binary, arguments, and environment.
   The PID is unchanged, so in the Docker deployment (the dispatcher
   is the container's PID 1) the container itself never restarts.
3. The current mode survives: it lives in the state file (section 8),
   which the new process image reads at startup like any other start.

### 17.3 Console behaviour

The banner appears whenever `restart_pending` is true — on page load
and immediately after any save (structured or raw) — with a restart
button. Clicking it calls the endpoint, polls `/health` until the
dispatcher answers again, and reloads the page.

### 17.4 Tests

The fingerprint is stable across formatting and changes on any real
edit; pending flips when the file on disk diverges; the restart
endpoint refuses an unloadable saved config and does not exec; the
endpoint is token-gated. The exec itself is behind an injectable
function so tests can observe it without re-executing.

## 18. Wake-ahead

When a mode is set explicitly (`POST /mode` or the console), the
dispatcher immediately sends one Wake-on-LAN packet to each machine
the new mode names — its default plus its role assignments (an
auto mode's wider active set, section 29.2, does not widen
wake-ahead; the scorer wakes on demand) —
that is asleep and has a MAC configured, provided the mode allows
waking. Machines already answering are left alone; machines the mode
forbids waking are never touched. Wake-ahead does not wait for the
machines to come up: requests still pass through `ensureUp`
(section 5.2), which waits and retries as before. It does not run at
startup or when a TTL expires into the default mode — only on an
explicit switch, because the switch is the operator's statement of
intent. Each wake-ahead is logged and recorded in the activity feed
as kind `wake`.

## 19. Embeddings endpoints

`POST /api/embed`, `POST /api/embeddings`, and `POST /v1/embeddings`
are proxied exactly like chat: the body's model field goes through
the same resolution (section 6) — roles resolve, explicit models pass
through untouched — and the response streams back as-is. Any Ollama
or OpenAI-compatible client can use the dispatcher for retrieval
workloads, not just generation.

## 20. Live throughput

The proxy observes response counters while streaming; the byte
stream is never altered. Ollama-native responses carry `eval_count`
and `eval_duration` in the final chunk, giving exact tokens per
second. OpenAI-compatible responses report token usage but no
durations, so their tok/s is estimated — completion tokens over the
measured generation window (first byte to last byte; a single-flush
response's window is its total time) —
and marked approximate everywhere it appears, so production traffic
is never dressed up as bench data. When a stream completes, its
route entry gains `eval_count`, `prompt_eval_count`, `tok_per_sec`,
and `tok_per_sec_approx`, and its `ms` becomes the total duration
(an aborted request keeps its time-to-headers). `GET
/admin/activity` also returns a throughput summary: average tok/s
per backend and model over the current ring. Everything lives in
the ring — a live view that resets on restart, not an audit trail
(section 15).

## 21. Input preview

So a feed row can be matched to the request that produced it, each
route entry also carries `input`: a short preview of what was asked.
The router already parses the request body for its model field
(section 6); the preview is one more field kept from that same parse.
Chat-shaped bodies yield the text of the last user message (system
prompts are never included); generate-shaped bodies yield the
prompt; anything else yields an empty preview. Content parts in an
array are concatenated. The preview is whitespace-collapsed and
capped at 160 characters. It lives only in the in-memory activity
ring (section 15) — never written to disk, gone on restart — and the
console shows it beside the requested and served models. The body
forwarded to the backend stays byte-identical; like section 20's
counters, this is read-only observation.

## 23. OpenAI-dialect backends (specified and built 2026-11-23)

Motivation: the Anton A/B (identical heavy fix job, both engines)
measured Ollama serving Qwen3.6-35B-A3B Q4_K_M at 15/15 quality,
40 tok/s generation, 281/263 s wall, against PolyStrata serving
the same model at UD-Q3_K_M: 15/15, 128/126 tok/s generation,
35/49 s wall. PolyStrata speaks the OpenAI API; gondola's backends
spoke only Ollama's. This section adds the second dialect so a
role can be served by an OpenAI-compatible backend where it wins.
Brain, utility, and coder stay on Ollama — PolyStrata is an MoE
engine with no build for those dense models.

23.1 A backend gains `dialect`: `"ollama"` (the default when
absent; existing configuration is untouched) or `"openai"`. Any
other value is a config error. OpenAI backends accept two further
optional fields: `api_key` (gondola's Bearer credential to the
backend) and `max_context` (informational, shown in the console;
gondola does not enforce it — an openai backend's context length
is its launch property, not a per-request option).

23.2 For an openai backend, `POST /v1/chat/completions` forwards
to the backend's own endpoint, byte-identical except the model
field, which follows the same resolution as sections 6 and 19 —
roles resolve, explicit models pass through untouched, a backend
404 returns loudly. A configured `api_key` sets the Authorization
header, replacing any client-supplied one. No Ollama-specific
fields are injected. Any other path routed to an openai backend
fails loudly with an error naming the dialect mismatch — never a
silent translation. Embeddings remain Ollama-dialect only.

23.3 Streams pass through unaltered. Throughput (section 20)
follows its OpenAI rule — usage-based estimate, marked
approximate — except when a non-streamed response carries a
server `timings` object (Strata sends one): its
`predicted_per_second` is recorded as exact.

23.4 `ensureUp` probes per dialect: Ollama `GET /api/version`,
openai `GET /health`; up is HTTP 200 whether or not a model is
loaded (a Strata server that idle-unloaded its model is up; the
chat request triggers the reload). Wake-on-LAN is host-level and
unchanged; wake-ahead uses the same per-dialect probe.

23.5 The settings page lists an openai backend's models from its
`/v1/models`; the console shows a backend's dialect in the mode
overview and edits dialect, api_key, and max_context alongside
the other backend fields.

Deployment on Anton (server side): the PolyStrata server runs the
UD-Q3_K_M model at 65536 context (Hermes's floor; verified by
re-running the A/B harness direct against the 64K config before
wiring: 15/15, generation above the Ollama floor), bound to the
LAN address with an install-generated API key and
`--idle-unload 300`, so the card returns to the brain between
heavy jobs. Rollout: a backend `AntonStrata` serves test mode's
heavy first (Phase 1); home heavy's Anton target switches through
settings alone only on the operator's word after Phase 1 evidence
(Phase 2), with Ollama's build kept installed as the instant
rollback. Non-goals: moving brain/utility/coder, multi-model
Strata serving, Jarvis's Strata, embeddings through Strata.

## 24. Warm residency (specified 2026-11-26; adapted to router backends and built 2026-12-04)

Motivation: when a request routes to a model that is not
currently loaded on a backend, the load dominates latency.
Measured on the reference fleet: a heavy request in November
took 53 s end to end, most of it model load, at ~58 tok/s
generation; on 2026-12-04 a fresh Hermes session stalled for
minutes, twice in one morning, while JARVIS's router loaded
the 14B before the first token. The load, not the inference,
is the latency problem. Gondola therefore keeps a configured
set of models loaded ("warm") on each backend, so routed
requests skip the load. Client requests are never created,
mutated, or delayed by this feature.

Adaptation note: this section was first specified on
2026-11-26 against Ollama backends (load-without-generating
plus a keep-alive horizon). The fleet later consolidated
on router backends (section 23's openai dialect), and the
mechanism below is the router one. The deltas from the
original draft are: residency is asserted through the
router's own API instead of Ollama's (24.3); the dialect
polarity of the config rule is reversed — `warm` now
requires a router backend (24.2); router residency does not
expire, so there is no keep-alive re-assertion cadence; and
a traffic-safety skip (24.7) was added, because on a
single-slot router a warm load evicts whatever is resident.
The design — per-backend exact model names, mode-scoped
eligibility, never wake, never unload, no client impact —
is unchanged from the draft.

24.1 Config. A backend gains `warm`: a list of exact model
names as the backend's router knows them (the same namespace
as `default_model`; on the reference fleet, `qwen3-8b`,
`qwen3-14b`, `qwen3-coder-30b`, `qwen3-4b-instruct`). Roles
are not accepted in the list: residency is a property of a
backend × model pair, and a role's model varies by backend
and mode. Absent or empty `warm` disables the feature for
that backend; existing configurations are unaffected.

24.2 Validation. A duplicate entry, an empty entry, or a
non-list value is a startup error with a clear message. A
`warm` list on a backend that does not speak the openai
dialect is also a startup error, not a silent no-op: v1
warming works through the router API, and an
Ollama backend's residency remains Ollama's own keep-alive
business. Whether a named model exists on the backend
cannot be known at startup — backends may be asleep, and
warming must never wake them (24.5) — so a missing model is
a runtime condition (24.9), not a config error.

24.3 Residency maintenance. A single background loop runs
every 60 s (plus one pass at startup). On each pass, for
every eligible backend (24.6) with a `warm` list, gondola
reads the router's `GET /models`: a warm model reported
`loaded` is resident and needs nothing — router residency
does not expire, so there is no re-assertion cadence; a
warm model reported `unloaded` is loaded with
`POST /models/load {"model": "<name>"}`, and the load is
confirmed by a `GET /models` readback before the model is
recorded resident — the router's status can lag the load
by a few seconds (observed live on Anton), so the readback
polls briefly before the outcome is believed either way. No tokens are ever generated
by warm traffic: the load endpoint starts the model without
a prompt. The load call uses its own bounded client (120 s),
never the unbounded proxy client. A model the router
reports as `loading` (someone else is loading it) is left
alone for that pass.

24.4 Pass-through guarantee. Warm traffic is originated by
gondola, addressed to the backend's router API, and carries
no client data. No client request is modified, and none
waits for a warm assertion: maintenance runs in the refresh
loop, never in the request path, and a request that arrives
to a cold model behaves exactly as it does without the
feature.

24.5 Wake behavior. Warming must never wake a sleeping
backend. Only real requests wake (section 18). A backend
that is unreachable (probed per dialect, section 23.4) is
skipped silently by the refresh loop; residency is
established when the backend is next observed up, including
after a real request wakes it.

24.6 Modes. A backend is eligible for warming only while it
is active in the current mode, under the one definition
section 29.2 states: an ordinary mode's default or a backend
its role assignments name, and every configured backend in a
`policy: auto` mode (the scorer can route to any of them). A
backend an ordinary mode marks ignored (or merely on-call by
prefix, pin, or alias) is never warmed: in the reference
fleet's home mode the gaming PC is on-call at most, so nothing
is held in its VRAM while its owner plays. Eligibility is
recomputed on every pass, so a mode change takes effect
without restart. Warming itself issues no unload calls;
releasing a backend that leaves the active set is section
29's job, and this loop never re-warms what it released while
the backend stays inactive.

24.7 Traffic safety. A warm load on a single-slot router
(Anton runs `--models-max 1`) evicts the resident model, so
asserting warmth must never swap a model out from under
work: a backend with in-flight proxied requests is skipped
for that pass, and so is a backend where a model other
than the warm candidate served a request within the last
5 minutes (a batch queue's inter-request gaps are still
live work). The skip is logged (WARM-SKIP). On a multi-slot
router the same rule is merely conservative; it costs at
most one pass of delay.

24.8 Engine groups. Per section 25.9: a warm assertion
against a grouped backend that is not its group's resident
is skipped and logged — warm never triggers a swap, and
never calls the group agent.

24.9 Failure behavior. Warming can never fail a request;
all warm-path errors are confined to the loop and the log. A
failed assertion (backend busy, load error) is recorded as
the model's last error and retried on the next pass — the
60 s loop is the only cadence, there is no retry storm. If
a warm model is absent from the router's model list, the
assertion is skipped, a WARM-FAIL line is logged once per
pass as a configuration problem, and the error is recorded
in the residency state, so a typo'd warm entry is visible
rather than silent. A backend that answers its dialect
probe but whose `/models` does not return the router shape
(a non-router OpenAI server) is marked unsupported for
warming: a WARM-UNSUPPORTED entry is logged in the activity
feed once per backend per hour, and the backend is skipped
thereafter. Nothing about an unsupported backend affects
routing to it.

24.10 Observability. `/admin/settings` gains a `warm`
object: per backend with a warm list, each model's
`resident` flag (last observed), `last_asserted` time, and
`last_error`, plus the backend's `unsupported` flag — read
from the loop's state. The router remains the ground truth
for what is loaded; the console's backend view already
reflects backend-reported models. Warm assertions do not
enter the activity ring and are not counted in request
statistics or throughput — the feed is a record of client
delegations. The hourly WARM-UNSUPPORTED notice (24.9) is
the only activity trace, and it is an admin event, not
request traffic.

24.11 Testing requirements. Config: valid `warm` parses;
duplicates, empty entries, non-list values, and `warm` on
an Ollama-dialect backend are startup errors. Maintenance:
a cold warm model is loaded via the router load endpoint
and, once resident, draws no further load calls across
passes. Eligibility: a mode-ignored backend receives no
warm traffic at all; on mode change, eligibility follows
the new mode without restart. No-wake: a sleeping backend
with a MAC receives no warm traffic and no magic packet.
Traffic safety: a backend with an in-flight request, or
one that just served a different model, is skipped.
Groups: a non-resident grouped backend is skipped; the
resident one is warmed. Failure isolation: with a warm
model deleted from the backend, client requests to other
models succeed and the error appears in the residency
state; a non-router backend is marked unsupported and
noted in activity at most once an hour. Pass-through: a
client request issued while a warm load is in progress is
forwarded byte-identical and answered without waiting for
the load. Statistics: warm assertions appear in neither
the activity ring nor the throughput summary.

24.12 Reference-fleet starting point (operator guidance,
not code). Always-on backend: `warm: [qwen3-8b]`, its brain
model. Gaming backend: `warm: [qwen3-14b]` — in away/dev it
stays ready; in home it is ignored and therefore never
warmed. Coder and heavy are deliberately excluded from the
starting sets: their jobs on this fleet are batch-shaped
and pay one cold load per run, while their residency cost
on a shared card is paid all day. An operator who disagrees
can add them; the config permits it.

## 25. Engine groups — one resident engine per GPU (specified 2026-11-29)

Motivation: Anton's 8GB card holds exactly one big engine at a
time. Measured 2026-11-29: llama-server serving qwen3-coder:30b
resident uses 7,610 MiB, and while it is resident Ollama cannot
load any model at all (a brain request never loaded, zero
tokens). Ollama serving its models likewise leaves no room for
the 30B. Any two-engine setup on this card therefore needs a
mutex: one resident engine, swapped on demand. (Same failure
shape as the November PolyStrata coexistence incident; this
section is the general fix.) llama.cpp also won the coder
benchmark the same night: 33.6 tok/s against Ollama's 28.3 on
the identical blob and prompt.

25.1 A backend may declare `group: <name>`. Backends sharing a
group name share one physical GPU resource. Within a group, at
most one backend is resident at a time. Gondola tracks residency
per group in memory (not persisted; see 25.6). A backend outside
any group is unaffected.

25.2 When a request targets a grouped backend that is not the
group's resident, gondola first runs an ensure step: it takes
the group's swap lock (one swap at a time per group; requests
for the group queue behind it), calls the group's agent
`POST /switch {"to": "<agent_name>"}` (see 25.4), waits for it
to report ready, marks the backend resident, and only then
routes the request. A grouped request holds the group lock for
its whole duration, so the resident engine is never swapped
away mid-generation. Ensure is synchronous, like the wake wait in
section 5 — the request that triggers a swap pays the swap
latency (~15–30s measured class: Ollama unload ~2–5s,
llama-server load ~12s, Ollama reload ~11s). There is no
background pre-swapping in v1.

25.3 If the agent errors, times out (60s cap), or reports
not-ready, the request fails loudly: 502 to the client, a
SWAP-FAIL log line, residency marked unknown. There is no
silent fallback to the other engine — the pass-through
guarantee (DESIGN.md) forbids quietly serving a different
model than the one requested. A failed swap never wedges the
group: the next request retries ensure from scratch. Swap
events never touch mode; mode stays the operator's signal.

25.4 The group agent is a small service on the backend host.
For the Anton group it is the revived engine switcher
(~/engine/engine.py on Anton, token-authed, LAN-only, port
8090), generalized from its PolyStrata-era form. It exposes
`GET /status` (VRAM used/free, Ollama resident models,
llama-server state, current resident as the agent sees it) and
`POST /switch {"to": "ollama" | "llama"}`, which performs the
swap and returns only when the target is ready: to llama —
unload all Ollama models (keep_alive 0), wait for VRAM to
drain, start llama-server (qwen3-coder:30b blob,
--n-cpu-moe 32, --alias qwen3-coder:30b, port 11437), wait for
/health 200; to ollama — stop llama-server and wait for VRAM
to drain (Ollama is a daemon and loads models on its next
request; there is nothing to start). The agent is the only
component that starts or stops processes; gondola never execs
anything on a backend host. The switch target is the backend's
`agent_name` — the name the agent knows that backend by
(`ollama` and `llama` in the Anton group) — not the gondola
backend name. The agent's token lives in its token file on the
host; gondola's config carries the same token for the group,
and it is never logged.

25.5 Fleet configuration (v1). A new backend `AntonLlama`:
dialect "openai" (section 23), URL http://10.0.0.80:11437,
model qwen3-coder:30b, `group: anton-gpu`. The existing `Anton`
backend joins the same group. Home mode: role coder routes to
AntonLlama; brain, heavy, and utility stay on Anton (Ollama).
Away and dev modes are unchanged (JARVIS, ungrouped). Resulting
behavior: the 08:00 health report (brain) runs on Ollama; the
08:05 digest (coder) pays one swap to llama.cpp and generates
~19% faster per token; the next Ollama request pays one swap
back. An interactive coder session holds llama residency until
an Ollama role is next demanded.

25.6 Residency starts as "unknown" on gondola start; the first
grouped request always runs ensure. The agent's /switch is
idempotent — switching to the already-resident engine is a
fast no-op that verifies health. Gondola exposes per-group
residency and the last swap result in /admin/settings. Swap
events are logged as SWAP and SWAP-FAIL lines, distinct from
ROUTE lines, so existing log consumers (the digest, the stats
producer) are unaffected.

25.7 Config validation (startup errors). A group name used by
only one backend is an error — a group of one is a config
mistake. Every backend in a group must name the same agent URL
and token; differing agent settings inside one group are an
error. A group declaration on a backend that is "ignored" in
every mode is allowed (consistent with section 24's warm
rules) but pointless.

25.8 Testing requirements. Unit: the validation rules in 25.7;
swap-lock serialization (concurrent requests for opposite
engines produce exactly one swap, the rest queue); an ensure
failure leaves residency unknown and the next request retries.
Live acceptance, all through production gondola in home mode:
(1) a brain request answers on Ollama at normal warm speed;
(2) a coder request shows a SWAP line, answers from llama.cpp,
and generates in the ~33 tok/s class on the standard bench
prompt; (3) a brain request again — swap back, normal answer;
the exact sequence that failed in the coexistence check now
passes; (4) the coder digest job test-fires and grades exact
against the log export, as it did on Ollama; (5) killing the
agent mid-swap fails the request loudly with a SWAP-FAIL and
the group recovers on the next request.

25.9 Out of scope (v1). JARVIS grouping (single engine, 12GB,
hands-off rules). PolyStrata revival (parked by the operator
2026-11-24; the group mechanism would admit it later as a
third Anton backend if it is ever un-parked). Idle timers and
automatic revert to Ollama (demand swap only; residency while
idle is harmless because the next demand swaps anyway).
Interaction with section 24 warm residency: warm sets are
per-backend and independent; a warm assertion against a
non-resident grouped backend is skipped and logged — warm
never triggers a swap.

## 26. Auto routing — shadow mode (specified and built 2026-12-02; steering live since 26.10)

Motivation: modes are blunt. Away sends everything to the big
machine, home sends everything to the always-on box, and the
operator has to know in advance which he needs. The router should
decide per request — light work to the light machine, heavy work
to the heavy machine — from facts it can observe: what is loaded
where, what is already in flight, and how fast each backend has
actually generated for that model.

26.1 Design framing. DESIGN.md invariant 4 (the mode is the
operator's signal) is preserved: auto routing is a *policy the
operator configures*, declared by a mode with `policy: auto`.
Gondola never changes its mode or its policy. Existing modes are
untouched. This section builds **shadow mode only**: the policy
scores every request and logs what it *would* have chosen, while
routing follows the current mode exactly as before. Enabling the
policy to steer requests is a later decision, gated on grading
the shadow log (26.7). Selecting a `policy: auto` mode in this
release routes by that mode's `default`, like any mode — the
policy itself never steers.

26.2 What the policy decides. Only the backend, and only in
shadow. Role requests would serve the winning backend's existing
role model (section 4.2). Explicit-model requests pass through
untouched: a backend is a shadow candidate for one only on
observable evidence it can serve that exact model (its default, a
family pin, a role override for it, or residency) — and when no
backend has any evidence, shadow keeps the actual route and says
so rather than inventing an inventory. An `X-Backend` pin is an
order: shadow records agreement and scores nothing. Grouped
backends (section 25) are candidates via their group: a
non-resident grouped backend is scored with a swap penalty
instead of a cold-load penalty, and its queue includes its group
peers' in-flight requests, because they share one GPU.

26.3 Signals. Only what gondola can observe itself: the role and
the estimated request/output size from the body; model residency
and `size_vram` from each backend's `/api/ps`; gondola's own
in-flight request counts per backend; the section 20 throughput
averages per backend+model; reachability in each backend's own
dialect; engine-group residency (section 25); and two new static
config facts per backend — `vram_gb` and `tier` (`light` or
`heavy`, the generation-rate prior used until throughput is
measured: 25 tok/s light, 50 heavy, 30 undeclared). Signal
snapshots are cached for 10 s and probed off the response path;
Gondola's own in-flight counts are refreshed on every snapshot,
never cached, and include routed requests still waiting for
admission. Live scoring and queue reservation are atomic, so a
concurrent decision sees the request before it.
Host telemetry (GPU utilisation, a game running on a backend) is
deliberately out of scope: gondola cannot see it, and does not
guess.

26.4 Scoring. For each candidate, in seconds:
`expected = queue + cold + wake + generation + failure`, where
queue is the backend's in-flight count times this request's
generation estimate, cold is the cold-load penalty (default 30 s;
the swap penalty, default 45 s, for a non-resident grouped
backend; zero when the model is resident, including under the
26.11b residency credit), wake is the wake penalty (default 20 s)
when the backend is down and the request may wake it, generation
is the estimated output tokens divided by the measured (or prior)
tok/s, and failure is the decayed penalty for recent routing
failures (default 120 s per failure within a default 90 s sliding
window; each failure's contribution decays linearly to zero as it
ages out). Lowest expected time wins, subject to 26.5. Every term
is printed in the shadow line; there is no hidden weighting.

26.5 Guardrails. (a) Wake: a down backend is a candidate only
when the request's role is in the policy's `wake_for_roles`
(default `coder`, `heavy`) and it has a MAC — light roles never
wake the big machine, the phase-1 form of the game veto. (b) Fit
ceiling: a model whose *observed* `size_vram` exceeds a backend's
`vram_gb` excludes that backend, unless the policy sets
`allow_spill: true`; with no observation there is no exclusion —
gondola does not guess a model's size from its name. (c)
Anti-flap: a challenger must beat the actually-routed backend by
`min_saving_pct` (default 20) or shadow keeps the incumbent.
(d) No candidate: shadow records that auto would have failed
loudly. It never proposes a substitute model.

26.6 Logging. Every routed request (when any mode declares
`policy: auto`; otherwise shadow is fully off) produces one
`SHADOW` line — current mode, requested model, would-be
backend/model, the actual backend/model and its expected time,
whether the choice would have changed, the top factor in words,
and every candidate with its score terms or exclusion reason —
and the same verdict in short form on the request's activity
entry (`shadow` field, section 15). Shadow evaluation runs in
its own goroutine after the route is recorded; it cannot delay,
fail, or alter the request.

26.7 Rollout and grading. Ship shadow, run it in production
unchanged, then grade: after at least 100 real requests, compare
each SHADOW line against what actually happened (durations, cold
loads, queues) and report agreement, would-have-been-faster, and
every wrong call with its reason. Enabling the policy requires
the operator's word after that report, and is a mode selection,
not a redeploy; switching back is the rollback.

26.8 Config (additions only; existing configs validate
unchanged). Backends gain optional `vram_gb` (non-negative) and
`tier` (`light` or `heavy`). A mode gains optional `policy`
(`auto` is the only value) and an `auto` block: `wake_for_roles`
(each must name a defined role), `min_saving_pct` (0–100),
`allow_spill`, the penalty overrides `wake_penalty_sec`,
`cold_load_penalty_sec`, `swap_penalty_sec` (non-negative; zero
means the 26.4 defaults), the estimator knobs
`classify_short_tokens` (27.6), `output_prior_samples` and
`output_prior_min_samples` (26.11a; non-negative, the minimum not
above the window), `residency_credit_minutes` (26.11b;
non-negative), and the failure-penalty knobs `failure_window_sec`
and `failure_penalty_sec` (26.4; non-negative; zero means the
defaults). Any other policy value, an unknown tier, or an
out-of-range field is a startup error.

26.9 Testing requirements. The scorer's decision table as unit
tests (light role never wakes a sleeping backend; heavy role
wakes it when the incumbent is busy; resident beats cold on a
short request; fit ceiling and its allow_spill lift; anti-flap on
a near tie; grouped candidate pays the swap penalty and its
peers' queue; no candidate is a loud failure, never a
substitution); explicit-model pass-through under shadow; the
26.8 validation rules; and a live-matrix test proving routing
outcomes are byte-identical with an auto policy defined versus
not, across role, explicit, unknown-explicit, header-pinned, and
model-less requests.

26.10 Steering (live, v0.12.0). Steering is enabled at the
operator's explicit order on 2026-12-02. The operator waived the
26.7 shadow grading gate after seeing shadow run in production:
no 100-request grading report precedes this enable, and the
"shadow only" framing of 26.1 and the gate in 26.7 are superseded
by this paragraph for the steering behaviour described here.
Shadow itself is unchanged and continues in every non-auto mode.

When the CURRENT mode declares `policy: auto`, the policy steers:
role requests and model-less requests are routed to the backend
the 26.4 scorer picks, evaluated on the request path from the
same signal snapshot shadow uses (the 10 s cache bounds the probe
cost), and the served model is the chosen backend's existing role
resolution (4.2) or default. The mode's per-role assignments do
not apply in an auto mode — the policy replaces them. Every
guardrail in 26.5 applies as scored, with these live readings:

- Anti-flap incumbent: the mode's `default` backend. A challenger
  must beat the default's expected time by `min_saving_pct` or
  the default serves — a stable home base, no flapping on
  near-ties. (In shadow the incumbent remains the actually-routed
  backend.)
- Wake: the mode's own `wake` switch still gates all waking. When
  it is off, the policy's wake list is emptied before scoring, so
  a down backend is not a candidate; the policy may only narrow
  the mode's wake permission, never widen it. Steering to a down
  candidate the role may wake uses the ordinary wake path.
- Explicit models: pass-through is unchanged. The policy chooses
  only among backends with 26.2 observable evidence for the exact
  model; with no evidence anywhere it declines and the normal
  Resolve outcome stands.
- Pins: an `X-Backend` header is never steered (and section 6's
  resolution order is unchanged).
- Groups: steering into a grouped backend flows through the
  section 25 ensure/swap exactly as a normal route to it does; a
  failed swap is the existing loud 502, with no fallback to
  another backend.
- No candidate: the request takes the mode's normal Resolve
  route — which fails loudly at an unreachable backend exactly as
  it would have before auto — never a substitute model.

A steered (or policy-kept) route logs one `AUTO` line with the
same candidate/score/factor detail as `SHADOW`, plus the chosen
backend/model and whether the policy's choice is what served, and
the activity entry records the auto reason in the same field.
Modes without `policy: auto` route byte-identically to v0.11.0,
with SHADOW logging unchanged. `policy: auto` combined with
`pin_default_model` is a config error: the policy chooses the
served model per request, so there is nothing to pin. The modes
view summarises an auto mode as routing per request by policy,
naming the default as fallback/incumbent only.

26.11 Estimator tuning (live, v0.13.2). Two scoring inputs in
26.4 were systematically wrong for the fleet as it now runs, and
are corrected here; the scoring terms below keep their meaning,
the formula carries the failure term of 26.4, and QueueSec remains
(in-flight + group peers) × GenSec.

(a) Measured output prior. The expected output size was the
request's explicit cap (max_tokens / num_predict) taken at face
value, so a client sending a ~34,000-token cap was scored as a
~21-minute generation while real responses run to a few hundred
tokens. The estimate now comes from the activity ring: per
backend+model, the eval_count of completed responses only
(eval_count > 0; errored or cancelled responses carry none and
never enter the prior), windowed to the last
`output_prior_samples` responses (default 50) and trusted once
at least `output_prior_min_samples` exist (default 5). The
prior is the window's p90 (nearest rank). One request has one
expected output size: candidates share the largest trusted p90
among the backend+model pairs that could serve it, because
per-backend histories are selection-biased and must not make a
slower backend appear to generate fewer tokens. Per candidate,
estOut = min(cap, shared prior) when both exist — the cap is a ceiling,
never the estimate — the prior alone when the request names no
cap, the cap when no prior is trusted, and the 512-token
default when neither exists. Negative sample counts are a
config error, as is a trust threshold above the window size.

(b) Openai residency credit. Residency evidence came only from
/api/ps, which openai-dialect backends (router backends)
do not serve, so both fleet backends paid the 30 s cold-load
penalty on every auto decision even with the model visibly hot.
An openai-dialect backend that is up, and whose most recent
completed response in the activity ring served its configured
default model within `residency_credit_minutes` (default 60),
is credited with that model resident: its ColdSec is 0. A newer
response for a different model, an entry older than the window,
or no entry earns no credit. The native path is untouched:
ollama-dialect backends still evidence residency via /api/ps,
and the group residency credit of 26.2 is unchanged. The credit
is applied to a copy of the signal snapshot; the snapshot
itself is never mutated. Both corrections apply identically to
the live path and to SHADOW scoring.

## 27. Model auto-selection (specified and built 2026-12-02; Phase 1)

Motivation: section 26 picks the machine, but the caller still
picks the class (brain / coder / utility). A model-less request
in an auto mode landed wherever residency put it — fastest, but
nobody decided which model fit the prompt. This section adds
that decision: when the caller does not specify, gondola
classifies the request, chooses the class, then section 26
chooses the machine.

27.1 Trigger. Classification runs only when the current mode
declares `policy: auto` and the request names no model and no
role — `model` absent, empty, or the literal `"auto"` — on a
chat-shaped path (`/v1/chat/completions`, `/api/chat`,
`/api/generate`), with no `X-Backend` pin. A request that names
a model or a role is routed exactly as before; classification
can never override, downgrade, or substitute a caller's
explicit choice, and pins are unaffected. In a non-auto mode,
`"auto"` remains an ordinary (unknown) model name.

27.2 What it chooses. One of the existing role classes —
`utility`, `brain`, `coder` (heavy remains retired to coder).
No new models are introduced. The chosen class is routed as a
role request: Resolve resolves it, then the section 26 scorer
picks the backend. If the chosen class is not a defined role,
the nearest defined class stands (brain first); if no class is
defined, the request is not classified.

27.3 Phase 1 classification (deterministic; signals from the
request body only, no extra model call, no added latency). Hard
rules, in order:

1. Tool payloads floor at brain. A request carrying `tools` /
   function definitions — or tool-shaped history — is an agent
   turn and never classifies below brain; if the tool set or
   the conversation carries code-editing signals (rule 2), it
   is coder.
2. Code signals in the latest user message → coder: code
   fences, diff/patch headers, stack traces, or a dominant
   share (≥ half, at least 3) of code-like lines.
3. Context fit escalates. A class's usable context is the
   largest `max_context` declared by a backend whose default
   model is the class's model on that backend (max_context
   describes the model a backend is built around, section 23).
   If the estimated prompt size (26.3 estimator) exceeds the
   class's usable context, escalate to the next class that
   fits. An unknown context never excludes a class — gondola
   does not guess; if no class provably fits, the highest
   class stands and routing serves or fails loudly as usual.
4. Short and simple → utility: latest user message under the
   policy's `classify_short_tokens` (default 120), no tools, no
   code, and a short history (≤ 4 messages) — unless the message
   carries strong reasoning signals (any hit from the scored
   fallback's reasoning-keyword set), in which case the scored
   fallback decides: a short question asking for analysis, a
   comparison, or a plan is brain work at any length.

Otherwise a scored fallback weighs prompt and history length,
reasoning-keyword and code-keyword density, and the requested
output size, with brain holding a prior as the safe generalist;
ties and low margins resolve to brain. Every classification
logs one line — `CLASSIFY model=auto class=coder
via=hard:code-fence features=[tools=false code=0.81 reason=0
len=412 hist=1 maxtok=0]` — and the route's activity entry records the
class and rule alongside the section 26 AUTO verdict.

27.4 Caller floor. `X-Min-Class: brain` (or `coder`; `heavy` is
accepted as the coder alias) floors classification: the result
is that class or higher, never lower. An unrecognised value is
not a class and is ignored. The header affects classification
only; named requests are never classified.

27.5 Phase 2 (specced, NOT built). A token-capped classification
call to the utility model may later break low-margin scored
ties, with both verdicts logged. It ships only after Phase 1
CLASSIFY logs have been reviewed, and is recorded here so the
log format and header contract do not change when it arrives.

27.6 Config. The `auto` block gains optional
`classify_short_tokens` (non-negative; zero means the default
120). Existing configs validate unchanged.

27.7 Testing. The classifier's tabletop corpus as unit tests
(tool turn ≥ brain; code-editing tool turn → coder; fence /
diff / stack trace / code-dominant → coder; one-line factual →
utility; long-context → escalated class; multi-turn chat →
brain); the floor (raises only, alias, invalid ignored); a live
matrix proving named-model, named-role, and pinned requests
route byte-identically to v0.12.0 and that `"auto"` in a
non-auto mode is still an ordinary model name; and the 27.9
completion entries, streaming and non-streaming.

27.9 Activity: response-completion line. Every routed request
that receives a response gains a paired activity entry of kind
`response` when the response finishes coming back: the same
backend, model, and status as its route entry, the total
elapsed time, and the token counts where the backend reported
them (usage on non-streaming responses; streamed responses
without usage report the elapsed time and the chunk count).
The entry is recorded after delivery completes — it can never
delay or alter the response — and the route entry's own
finalisation (section 20) is unchanged. In the console it is
the receipt that closes the loop the route line opens: the
measured outcome beside the section 26 estimate.

## 28. Serving parameters — gondola-managed router settings (specified and built 2026-12-03)

Approved by Ryan 2026-12-03 with the draft's three open questions
resolved as recommended: (1) apply is explicit-only, never a side
effect of saving settings; (2) `expected_min_ctx` is per-backend;
(3) Anton's engine agent gains the `/preset` endpoint (28.11).
Ships in v0.14.0.

28.1 Problem. Both production backends are routers whose
spawn-time parameters live outside gondola.
The parameters that decide whether serving actually works —
context size, CPU-MoE split, KV cache type, GPU layers — are
spawn-time settings set outside gondola: on Anton by a hand-kept
presets.ini, on Jarvis by the operator's launch command. Gondola
routes to these backends without knowing or controlling any of
them, and mismatches fail silently at the client. Evidence,
2026-12-03: Jarvis's router spawned instances with stock
settings (coder n_ctx 4096, brain n_ctx 9984) while a client
sent ~24,800-token requests; every request bounced with a
llama.cpp context-overflow 400, the client read it as a session
problem and died, and the only record was scattered across log
files on two machines. Anton never hit this because its presets
carry explicit context sizes. Goal: gondola holds the desired
serving parameters for each router backend, renders and applies
them where it has a channel, stages them where it does not,
continuously observes the effective parameters, and surfaces
drift loudly — before a client eats the failure.

28.2 Definitions. *Serving parameters*: the per-model set in
28.3. *Desired*: the parameters in gondola's config (28.4).
*Observed*: the parameters a loaded instance was actually
spawned with, read back from the router (28.7). *Drift*:
observed ≠ desired (after the train-cap rule, 28.10), or
observed ctx-size below the backend's `expected_min_ctx`.
*Apply tier* (per backend): `auto` where gondola has a host
channel to write the preset file (Anton, via the engine agent,
28.11); `manual` where it does not (Jarvis — gondola stages,
the operator relaunches, gondola verifies).

28.3 Parameter set (v1). `ctx-size`, `n-cpu-moe`,
`cache-type-k`, `cache-type-v`, `n-gpu-layers`, `parallel`.
This is a closed set: config validation rejects any other key
loudly, naming the backend, model, and key. Growing the set is
a config-schema change, not a code hunt.

28.4 Config. Each router backend gains an optional `serving`
block: `tier`, `preset_path`, `expected_min_ctx`, and `models`
— a map from router model ids (the names in the router's
/models, not gondola role names: serving is a property of the
engine, not the routing) to parameter maps. The auto tier
writes through the backend's section 25 agent channel
(`agent_url` / `agent_token`), which validation therefore
requires for tier `auto`. Non-router backends (the ollama
dialect) reject a `serving` block at load. Fleet example:

```yaml
backends:
  Jarvis:
    url: http://10.0.0.152:9931
    dialect: openai
    serving:
      tier: manual
      preset_path: 'C:\llama-models\presets.ini'
      expected_min_ctx: 65536
      models:
        qwen3-14b:        { ctx-size: 65536 }
        qwen3-coder-30b:  { ctx-size: 65536, n-cpu-moe: 24 }
        qwen3-4b-instruct: { ctx-size: 65536 }
  Anton:
    url: http://10.0.0.80:11437
    dialect: openai
    agent_url: http://10.0.0.80:8090
    serving:
      tier: auto
      preset_path: /home/ryan/llama-models/presets.ini
      expected_min_ctx: 32768
      models:
        qwen3-8b:         { ctx-size: 65536, cache-type-k: q4_0, cache-type-v: q4_0, n-gpu-layers: 99 }
        qwen3-coder-30b:  { ctx-size: 32768, cache-type-k: q4_0, cache-type-v: q4_0, n-cpu-moe: 32 }
        qwen3-4b-instruct: { ctx-size: 65536, cache-type-k: q4_0, cache-type-v: q4_0, n-gpu-layers: 99 }
```

The Anton block is the fleet's hand-kept presets.ini imported
as the starting desired state (no behaviour change on
adoption). Jarvis's `n-cpu-moe: 24` is a proposed starting
value, flagged untested.

28.5 Rendering. Gondola renders a backend's complete
presets.ini from config — the whole file, single source of
truth; hand edits to the file are overwritten on the next
apply and detected as drift until then. Rendering is
deterministic (models and keys sorted) so diffs are
reviewable. Per-model .ini files dropped into a models
directory are silently ignored by the router (proven during
the two-backend consolidation): the single `--models-preset`
file is the only carrier. A manual-tier backend whose router
was launched without `--models-preset` can satisfy desired
values via launch flags (e.g. `-c 65536` inheritance); 28.7
compares observed values, not files, so that state reads as
satisfied, not drift.

28.6 Apply. Applying is an explicit action
(`POST /admin/serving/apply`), never a side effect of saving
settings; a save changes desired state only. Auto tier, in
order: (1) for each model whose parameters changed, wait for
its in-flight count to reach zero (poll; 120 s timeout — on
timeout, abort with a loud error, the host untouched: nothing
written, nothing unloaded); (2) `POST /models/unload` for
each changed model ("not running" is a state, not an error);
(3) render the preset and write it via the host channel
(28.11); (4) `GET /models?reload=1` on the router; the model
respawns with new parameters on its next request, or
immediately when the apply call sets `load_now` (a load that
answers "already running" proceeds to the wait); (5) verify
per 28.7 on next load — with `load_now`, synchronously, and
a mismatch rolls back (28.8). The unload-before-reload order
is drill-proven on the fleet's router build (2026-12-03): a
preset reload drops loaded models from the router's
registry, after which unload fails with "model is not
running" while the instance still holds its memory — the
originally drafted write → reload → unload order cannot
work on this build.
Manual tier: apply marks the desired state *staged* and
returns the rendered preset plus the launch line; when gondola
observes a loaded instance whose spawn arguments match the
staged values, the state flips to *verified* automatically.
Nothing about manual tier blocks routing. Requests arriving
while their model is unloaded for an apply wait for the
respawn under the same lock discipline as section 25 swaps;
an apply never fails an in-flight or queued request. (The
serving subsystem counts in-flight requests per model for the
drain; the section 26 counter is per-backend.)

28.7 Detection and drift (always on). Gondola polls each
router backend's `/models` on the health cadence (in this
codebase health is read-driven: /health and /admin/serving
refresh observations through a five-second cache) — per model:
loaded state, spawn arguments parsed into observed parameters,
train context. Passively, when a proxied response is a
llama.cpp context-overflow 400, gondola parses `n_ctx` from
the error body and records it as the observed ctx-size for
that backend and model; the recording happens after delivery,
off the response path. Drift is computed per model and
surfaced in /health (a per-backend `serving` detail), the
console (a Serving section with a drift badge), and the
activity feed — one `SERVING-DRIFT` line per state change,
never per poll. `SERVING-APPLY`, `SERVING-VERIFY` (pass or
fail), `SERVING-APPLY-FAIL`, and `SERVING-REVERT` lines record
applies and their readbacks, with old → new values.

28.8 Failure handling and rollback. Before overwriting, an
apply reads the preset currently on the host back through the
agent (`GET /preset`), so rollback restores the bytes that
were actually serving; gondola also retains the last-applied
content per backend in memory (like the activity log; a
restart re-adopts the config as desired) for agents without
the read endpoint. If a
respawned instance fails to load, or loads with arguments
that do not match desired, gondola (auto tier) restores the
previous preset, reloads, forces a load of the affected model
on the old parameters, and logs `SERVING-APPLY-FAIL` with the
cause verbatim. A bad edit must never leave a model unloaded
or serving worse than before the apply. Manual tier: a failed
verification keeps the staged state and shows the mismatch.
Revert (`POST /admin/serving/revert`) restores the desired
state from before the last apply as the effective desired —
via a runtime override, so the config file keeps the newer
values and a restart re-adopts them — and applies or stages
it like any other apply.

28.9 API and console surface. The settings document (section
16) carries the `serving` blocks; renames (16.4) do not affect
them (they key on router model ids, not backend names).
`GET /admin/serving` — per backend: tier, preset_path,
desired, observed, per-model drift, staged/verified state.
`POST /admin/serving/apply` `{backend, load_now?}` — 28.6;
returns per-model results. `POST /admin/serving/revert`
`{backend}` — 28.8. `GET /admin/serving/preset?backend=<name>`
— the rendered presets.ini (text/plain); for manual tier the
launch line rides in the `X-Gondola-Launch-Line` response
header (and in the /admin/serving view), so the body stays a
file the operator can save verbatim. Console: a Serving
section lists each router backend with desired vs observed
per model, the drift badge, and Apply / Revert /
Copy-launch-line actions according to tier; desired values
are edited through Settings.

28.10 Validation. Unknown parameter key: config load error
naming the backend, model, and key. `ctx-size` below 1024:
config load error. Tier other than `auto`/`manual`, a missing
`preset_path`, an empty model set, tier `auto` without
`agent_url`: config load errors. Desired `ctx-size` above the
model's train context (when the router reports one) is not an
error — llama.cpp caps silently, so drift compares both sides
capped at the train context, and the cap itself is shown in
the serving state (qwen3-14b: desired 65536, cap 40960,
observed 40960 = satisfied).

28.11 Companion lab work (not gondola code). Anton's engine
agent gains `POST /preset` (existing token auth): it writes
the request body to the serving block's configured preset
path, nothing else; `GET /preset` reads that same path back
for 28.8's rollback capture. Jarvis's router is relaunched once with
`--models-preset C:\llama-models\presets.ini` alongside the
`-c 65536` fix, after which the launch line never changes
again.

28.12 Tests. Golden-file preset rendering (deterministic,
the 28.4 fleet example); validation rejections (unknown key,
ctx floor, serving on an ollama backend, auto without an
agent); drift computation (mismatch, the train-cap rule,
launch-flag inheritance satisfying desired, the
expected_min_ctx floor); spawn-argument parsing;
overflow-400 parsing from the recorded 2026-12-03 error body;
an apply cycle against a fake router and agent; rollback on a
bad spawn; manual-tier staging; and the pass-through guard —
after a full apply cycle, requests naming a model explicitly
reach the backend with that exact name.

28.13 Non-goals. Ollama-dialect backends (no serving
management). Auto-apply on settings save. Router launch flags
other than through the rendered launch line (models-max,
host/port stay operator territory). A Jarvis host agent —
manual tier is the Jarvis story until one exists.
Embedding/pooling parameters and sampling defaults (client
concerns).

## 29. Mode-exit release — switching modes frees the machine that leaves (specified 2026-12-06; built 2026-12-10)

Approved by Ryan with the draft's three decisions resolved as
recommended: release is default ON for router backends with a
per-backend opt-out (D1); a backend with live traffic defers
until it drains (D2); dev-TTL expiry counts as a mode change
(D3). Ships in v0.18.0.

29.1 Problem. Section 24 asserts residency on machines
entering service; nothing released it on machines leaving.
Evidence, 2026-12-06: the mode switched away -> home before
the operator gamed on JARVIS. Gondola stopped routing there,
but JARVIS's router still held three models resident — RAM and
VRAM stayed pinned until they were unloaded by hand through
the router API. The mode switch is the operator's statement
that the machine is out of service; freeing it is part of the
switch.

29.2 Active, defined once. A backend releases when a
transition takes it from active to inactive, and "active" is
a config-level fact shared with section 24.6 (`modeActive`):

- An ordinary mode activates its `default` and the backends
  its role assignments name. A backend reachable only by an
  `X-Backend` pin, a bare alias, or a model-family prefix is
  on-call, not active: the mode itself assigns it nothing.
- A `policy: auto` mode activates **every configured
  backend**. That is what the section 26 scorer does, not a
  simplification: it scores every backend for a role or
  model-less request, any backend that is up can win
  regardless of the mode's default or its replaced role
  assignments, and a down backend with a MAC can win and be
  woken when the mode allows waking and the role is in
  `wake_for_roles`. The per-request exclusions — down with no
  wake path, an observed VRAM fit ceiling, no evidence for
  one explicit model — are dynamic scoring facts, so they do
  not shrink the set a later request can route to. On the
  reference fleet this is the whole point: auto names only
  Anton, but it can route to and wake JARVIS, so auto -> home
  releases JARVIS.

A backend active in both modes is never touched.

29.3 Trigger. Every successful mode transition observed
after startup: an explicit set (`POST /mode`, the console,
the CLI) and a TTL expiry falling back to the default mode,
which is a mode change like any other (D3). Mode reads and
sets are serialized in the mode manager, so each transition
is observed exactly once; a TTL that expired before an
explicit set transitions first, then the set transitions
from the fallback. The transition only queues the exits — an
attempt runs in its own goroutine, so the switch itself never
blocks or fails on a release. Setting the mode already in
effect transitions nothing. Startup releases nothing,
including a TTL that expired while the process was down: the
starting mode is resolved before the transition hook is
installed, so a restart never unloads a fleet on its own
initiative.

29.4 Action. For each exiting router (openai-dialect)
backend: `GET /models`, then `POST /models/unload` for every
model reported `loaded` — all of them, not just the warm set,
because the backend is out of the serving path entirely.
Calls carry the backend's API key when one is configured,
through the same router helpers section 24 loads with, on
bounded clients (never the unbounded proxy client). A model
reported `loading` is neither interrupted nor forgotten: the
release stays pending and the next tick frees it once it
lands. A transient router failure likewise stays pending and
logged (`RELEASE-FAIL`); the 60 s maintenance tick is the
only retry cadence. Engine groups (section 25) are no
exemption: an exiting grouped backend releases its resident
engine model the same way, with no swap and no agent call —
deferred while a peer request holds the group lock, since the
group is one physical GPU.

29.5 Drain safety. Never unload under live traffic (D2). The
guard is the section 15.6 in-flight registry — queued and
generating alike, including a budgeted request the section
30 admission queue is holding, which the section 26 counter
deliberately does not count yet — plus a per-backend traffic
gate that closes the race around it. A proxied request holds
its backend's gate read-locked from just after it enters the
registry until the handler returns; release checks the
registry, then try-locks the gate. A request that registered
and took the gate between the check and the try makes the try
fail; a request that arrives during an unload waits at the
gate, visible as a queued registry entry, then cold-loads as
it would on any unloaded backend. No window lets an unload
and a Gondola-committed request to the same backend run at
once. A deferred release retries on the section 24
maintenance tick, unbounded but logged (`RELEASE-DEFER` with
the reason); a backend that never drains keeps its models
and the log says why. A flip back to a mode where the backend
is active again cancels its pending release outright, and an
attempt already running stops between models when its entry
is cancelled or replaced.

29.6 Never wake to free. An unreachable exiting router backend is
skipped silently and dropped — it is off or asleep, so there
is nothing resident to free, and a machine that later wakes
for its owner must not be unloaded by a stale queue entry.
The release path holds no wake machinery at all; wake
behaviour everywhere else is unchanged, including section
18's wake-ahead targets.

29.7 Non-router backends. Unload is a router-API operation.
An exiting backend of another dialect, or an openai backend
whose `/models` proves it is not a router, gets one
loud activity note per mode exit (`RELEASE-UNSUPPORTED`, the
section 24.9 pattern) and is otherwise skipped; the pending
entry is dropped, so the tick never repeats the note.

29.8 Config. Per backend, `release_on_mode_exit: false`
opts a machine out — its models stay resident across mode
exits. Absent (or true) releases (D1). The field is a pointer
bool, so an explicit false survives YAML and the section 16
settings document distinctly from absence; a console save
can neither lose the opt-out nor invent one. There is no
console control for it yet, on the section 24 `warm`
precedent: it is set in the file and round-tripped untouched.

29.9 Logging and statistics. One `RELEASE backend=...
model=... modes=<old>-><new>` line and one activity entry
(kind `release`) per model unloaded, plus the `RELEASE-DEFER`
/ `RELEASE-FAIL` / `RELEASE-UNSUPPORTED` lines above. Release
is an admin event like section 24's warm note: throughput
counts only `route` entries and the section 26.11 priors only
`response` entries, so release traffic enters no traffic
statistic. A released warm model is also cleared from section
24's last-observed residency, so `/admin/settings` never
claims a model the router no longer holds.

29.10 Pass-through. Release never substitutes or reroutes
anything, and no client request is modified. An explicit
request can still name a model on a released, on-call backend
and is forwarded byte-identical; when the backend becomes
active again its models cold-load on demand exactly as before
this section, or are re-warmed by section 24 if configured.
The one request-path cost is the traffic gate: a request that
arrives during its backend's unload waits for that unload
(bounded calls, seconds) instead of racing it.

29.11 Tests. The active definition (ordinary default/roles,
on-call excluded, auto activating every backend even with
waking off); the realistic fleet end to end — beta warmed in
an auto mode that names only alpha, every resident model
unloaded on auto -> home with the API key carried, alpha
untouched, release excluded from throughput, no re-warm in
home, and an explicit named-model request afterwards
byte-identical; drain deferral for a queued then generating
registry entry, then release; the traffic gate held with no
registry entry visible; flip-back cancellation; unreachable
skipped with no magic packet; the opt-out; one unsupported
note per exit for both an Ollama backend and an openai
non-router; a grouped backend; dev-TTL expiry through the
same machinery; startup releasing nothing; a loading model
deferred then freed; the immediate attempt after a switch;
concurrent ticks unloading each model once; and the settings
round trip preserving explicit false versus absence. The
release suite passes under `-race`.

## 30. Admission control and queue priority (specified and built 2026-12-07)

Approved by Ryan 2026-12-07 with the draft's eight decisions
(D1–D8) resolved as recommended: the budget is the backend's
declared `max_context` (D1); an oversize request is admitted
alone, never rejected (D2); priority is role defaults plus the
`X-Priority` header (D3); starvation is guarded by aging (D4);
the status spec's Part C registry shipped first and this
section extends it (D5); admission applies in all modes (D7);
a queued wait has no Gondola-side timeout (D8). Ships in
v0.16.0.

30.1 Problem. Gondola was the only component that saw every
request's size and sender before commitment, and it did no
scheduling. Evidence, 2026-12-07: Anton's llama.cpp router
holds one 65,536-token KV pool; Gondola passed a 24,112-token
brain turn and a 41,975-token coder turn through together
(66,087 > 65,536) and the router killed both mid-flight when
the pool ran dry. Afterwards the router's priority-less FIFO
held a 6m05s background coder turn while the operator's
interactive chat retries timed out and died — and the activity
UI labelled those dead turns 502 "backend connect failed,"
blaming a backend that never failed. Anton-side mitigations
(router `parallel = 1`, Hermes's 300s stale timeout) are
operator territory; scheduling is Gondola's half.

30.2 Budget and admission. A backend that declares
`max_context` (§23) has a token budget (D1: config, never
probed — Gondola cannot observe a router's KV pool and does
not guess). Gondola tracks the sum of admitted-but-unfinished
requests' estimated sizes against it. The estimate is the §26
input estimate plus the §26.11a shared reserved output
(`admissionEstimate`): one accounting, so
scoring and admission can never disagree about a request's
size — with a trusted prior the 34k cap reserves the prior,
not the cap. A request that does not fit the currently-free
budget queues inside Gondola and is admitted as in-flight
work completes. Admission is a WHEN decision taken after
routing's WHERE/WHAT is final, in every mode (D7): it is a
proxy-path safety property, not a policy-mode feature. A
backend with no declared budget is never queued — pass-through
exactly as before this section. A fresh arrival never queues
behind a wake: admitted at once when it fits, it takes the
ordinary synchronous wake path; only a request that actually
queued is gated on liveness when its turn comes, and it is
never failed for its backend's death nor rerouted (§30.2.3 of
the draft; implemented in `admissionController.acquire`).

30.3 Oversize. A request whose estimate exceeds the whole
budget is admitted alone when the backend is empty — the only
state in which it can ever run (D2). It is never rejected and
never truncated, and its admission is logged (`ADMIT-OVERSIZE`).
While it runs, the backend is its alone.

30.4 Priority. Priority orders admission only: it never
interrupts a request already generating, never moves a
request to another backend, and never substitutes a model.
Classes, highest first: interactive, normal, background. Role
defaults (D3): `brain` is interactive (the operator typing);
`utility` and explicit named routes are normal; `coder` and
`heavy` are background (the lane and the cron). An `X-Priority`
header carrying `interactive`, `normal`, or `background`
overrides the default; an unrecognised value is ignored and
the default stands (the §27.4 precedent — a header a client
got wrong must not become a routing failure). The header is
consumed by Gondola and never forwarded upstream. Within a
class, admission is FIFO by original enqueue time, and only
the head of the queue is admitted — head-of-line blocking is
what keeps the budget accounting and the class order the same
fact. Starvation guard (D4): aging. A waiter's effective class
rises one step per `queue_aging_sec` waited (top-level config,
default 300; zero in the file selects the default, negative is
a startup error), computed from the enqueue timestamp at
admission time — no timers — while the FIFO tie-break always
uses the original enqueue time, so an aged waiter can never
leapfrog a request that was ahead of it in the class it joins.

30.5 The queued wait. A queued request holds its client
connection open with no Gondola-side timeout (D8): the wait
is the feature (DESIGN.md invariant 3, the wake-wait
precedent), and the client's own timeout and cancellation are
the escape. Gondola invents no 503 for a wait its clients did
not choose.

30.6 Cancellation and honest labels. The proxy builds the
upstream request with the client's context, so a generating
request's cancellation already propagated; this section adds
the queued half and the honest recording of both. A disconnect
while queued removes the request from the queue immediately;
it never held budget (the charge happens only at admission)
and no upstream request is ever built for it. Outcomes are
classified mechanically, by the client's context at the moment
of the error, at every exit where the distinction is knowable:

| Outcome | Log line | Activity record |
|---|---|---|
| Client cancelled while queued | `QUEUE-CANCEL` | route entry, status 499, Detail `client canceled while queued`, Ms = the wait; no response entry |
| Client cancelled while generating | `ROUTE … CANCELED` | response entry (§27.9), Detail `client canceled while generating`; when the upstream call itself is aborted before headers, the route entry carries the label with status 499 |
| Genuine backend connect failure, client context live | `CONNECT-FAIL` (unchanged) | route entry, status 502, Detail `backend connect failed` (unchanged) |

499 is the de-facto client-closed-request code (nginx
convention); the UI renders the Detail text, not the number.

30.7 Visibility. The admission queue lives in the §15.6
in-flight registry — no second registry (D5: Part C shipped
first, as v0.15.1; this section extends what it finds). Each
registry entry for a budgeted backend carries `est_tokens`
(the §30.2 admission estimate), `queue_position` (1-based, in
admission order; 0 once admitted), `priority_class` (the
declared class), and `effective_class` (reported only when
aging has promoted the entry past its declared class). A
queued state in the registry now has a real referent: held by
admission, at a known position, in a known class, at a known
size.

30.8 Pass-through. Admission never changes the backend, the
model, or a single byte of the request (§30.6 of the draft):
a named-model or pinned request emerges from the queue
exactly as Resolve decided it, proven by test with model and
body byte-identical after queueing. Priority and queueing
change WHEN a request starts on its own backend, never WHAT
serves it.

30.9 Tests. Budget accounting from the real estimator path
(including the no-history 512 fallback and the cap-as-ceiling
prior case); priority ordering across classes with FIFO
preserved inside each; header override in both directions and
the garbage-header fallback; the aging guard, including that
an aged waiter never overtakes an earlier same-class arrival;
queued-cancel removal and its 499 record (no budget held, no
response entry, no backend contact); oversize-alone admission;
the wake gate; named-model pass-through under queueing;
label classification (cancellation in flight and mid-stream
versus a genuine transport failure with a live client); and
unchanged completion labels. The admission, priority, and
label suites pass repeatedly under `-race`.

## 31. Background output bounds (specified and built 2026-12-07)

Approved by Ryan 2026-12-07 with the draft's nine decisions
(D1–D9) resolved as recommended: the background cap defaults
to 2,048 tokens (D1) and binds clients who set a higher cap,
not only those who set none (D2); the abort threshold is 60s
(D3) and the backstop is on by default (D4); the config scope
is a global cap plus per-role overrides (D5); utility stays
normal class and unclamped (D6); long-form exceptions are
operator-granted per-role overrides only (D7); the aborted
client's shape is an honest 499 under its own label (D9).
Ships in v0.17.0.

31.1 Problem. §30 fixed who starts and in what order, but
nothing bounded how long a background generation may run.
Evidence, 2026-12-07 evening: one background generation on
Anton reached 10,559 tokens at ~31.5 tok/s (≈5.6 minutes,
still running when observed) — a lane report session — and
successive long background generations (1,700–10,500 tokens)
monopolised the single slot all evening. Behind one of them
an interactive brain request queued, hit its client's 300s
stale timeout, and died. The cause chain: Hermes has no
main-turn output-cap knob, lane briefs never ask for brevity,
clients often send no cap at all — and Gondola passed
`max_tokens` through untouched, so the backend generated
until EOS or the context wall. Gondola is the only component
that knows a request's class before commitment; bounding
background output is its half.

31.2 The clamp. A request whose resolved §30 class is
background — the declared class from `requestPriorityClass`,
never the aged effective class — has its output cap rewritten
before estimation and proxying: the effective cap is the
per-role override when `background_output_caps` names the
request's role, else the global `background_output_cap`
(default 2048; a role value of 0 exempts the role). A client
cap above the effective cap is lowered to it; no cap has the
cap inserted; a cap at or below stands untouched — the clamp
is a ceiling, never a floor. The fields rewritten are the
dialect's own (`max_tokens`, `max_completion_tokens`,
`options.num_predict`), on generation paths only
(`/v1/chat/completions`, `/api/chat`, `/api/generate`).
Interactive and normal requests are never clamped, and an
`X-Priority` header exempts or subjects a request exactly as
it reclasses it for the queue: one class resolution, read by
the clamp, the queue, and the registry alike. Clamp before
estimate is load-bearing: the §30 admission charge and the
§26 score are computed from the clamped body, so a background
request never reserves the cap its client fantasised about.
A clamped generation ends at `finish_reason: "length"`,
indistinguishable from one whose client set the cap itself;
it is a completion — its charge releases as any completion's
does, and its measured eval_count enters the §26.11a prior
window like any other (background priors honestly drift
toward the cap). Every fire is logged
(`CLAMP backend=... cap=... client_cap=...`, with
`client_cap=0` recording an insertion) and the registry entry
carries `clamped`.

31.3 Preempt-by-abort. The clamp bounds generation, not
prefill (a 50,880-token prompt costs ~240s before its first
token), so one narrow exception amends §30's "priority never
interrupts a generation in flight": when an interactive
request has waited in a budgeted backend's admission queue
beyond `abort_wait_sec` (default 60; also the per-backend
cooldown), and the work blocking it is a background
generation, Gondola aborts that one generation. Every
admitted request's upstream context is a child of its
client's context with a Gondola-held cancel, registered
against the request's registry id for exactly its admitted
lifetime; an abort is Gondola calling that cancel — from the
backend's point of view an ordinary client disconnect, which
is the mechanism router backends already honour. Selection is
deterministic: candidates are the backend's in-flight
generations (prefill included) whose declared class is
background; a candidate qualifies only if freeing its
admitted estimate would make the waiter admittable, walking
the queue in admission order; among qualifying candidates
the longest-running (earliest admission, ties by lowest
registry id) is aborted. Guardrails: at most one abort per
interactive wait; the per-backend cooldown; interactive and
normal generations are never candidates, at any threshold,
ever; only a declared-interactive waiter can trigger one,
and only while it is still queued with its client connected.
The evaluation runs from the waiter's own queue loop on its
existing probe rhythm — no new goroutine, no tighter polling.
On an unbudgeted backend there is no queue and no waiter, and
the backstop does not exist there (§30's doctrine: no
declared budget, no scheduling). There is no "off" encoding
for the threshold: zero selects the default, and a threshold
beyond any plausible wait disables the backstop in practice.

31.4 The aborted client's outcome. Gondola ended the
request, not its client, so §30's context test does not
classify it and the outcome is explicit: if nothing has been
written, the client receives HTTP 499 with
`{"error": "generation aborted for interactive priority"}`;
if streaming has begun, the stream terminates without the
terminal chunk — no invented finish. The route entry records
status 499, Detail `aborted for interactive priority`, Ms the
admission-to-abort span; no §27.9 response entry is created,
so the killed generation's partial token count never enters
the output priors. The admission charge releases by the
ordinary deferred path as the upstream error unwinds, which
is what admits the waiting interactive request. One abort
leaves two records, cross-referenced by backend and time: the
`ABORT backend=... model=... waited_ms=... aborted_model=...
aborted_ms=...` log line on the waiter's behalf, and the
aborted request's own route entry.

31.5 Pass-through. The clamp modifies a request parameter,
never the model (invariant 1 governs model resolution, and
§31 changes none of it): the model named is the model served,
the backend chosen is the backend routed, the prompt bytes
are untouched, and the one rewritten field is logged, as
invariant 1 requires of every rewrite. Interactive and normal
requests are forwarded byte-identical, including requests
that omit `max_tokens` entirely. The abort changes no byte
of any request; it ends one background request early, loudly,
under its own label, in favour of a waiting one — and the
interactive request that benefits is itself proxied
byte-identical. Tests prove the guarantee: a table-driven
body diff showing exactly one field differing when the clamp
fires, byte-identity for interactive/normal/pinned/raised
requests and for non-generation paths, and the no-silent-
clamp assertion (every fire produces its log line and
registry marking).

31.6 Config. Top-level fields, zero/omitted = the documented
default, negative = a startup error, all round-tripped
through `/admin/settings` alongside the `Config` fields:
`background_output_cap` (2048), `background_output_caps`
(per-role overrides; 0 exempts the role; undefined roles are
a startup error), `abort_wait_sec` (60). Per-backend caps
are deliberately not offered (D5): the harm bounded is time
holding a slot, and the backends' speeds differ by less than
the cap's slack. The same change carries `queue_aging_sec`
into the settings document: it lived in `Config` but not in
`settingsDoc`, so a console save silently dropped it.

31.7 Tests. Clamp arithmetic across both dialects' cap
fields and the no-cap insertion; class scope (never clamped:
role-default, classified, pinned, and header-raised
interactive/normal; clamped: a header-lowered brain request);
order of operations (the admission estimate and the registry
`OutCap` carry the clamped cap); role overrides and the
0-exemption; the pass-through body-diff and byte-identity
suite; abort selection (longest-running; no abort when the
blocking work is interactive/normal or the release would not
unblock); the guardrails (one per wait, the cooldown and its
expiry, a departed waiter authorising nothing); the abort
record (499 and its label before headers and mid-stream, the
truncated stream, no response entry, no prior pollution, the
charge fully released); clamp and abort composed; and the
config validation and settings round-trips. The clamp and
abort suites pass repeatedly under `-race`.

## 32. Wake-on-demand efficiency (specified and built 2026-12-13)

Motivation (audit finding #4): `ensureUp` (5.2) coalesced concurrent
wakes but had no memory across attempts. Every request routed to a
cold backend re-entered the wake loop and could block for
`wake_timeout`, and magic packets were sent even when the machine
was up but its service was down.

32.1 Per-backend wake cooldown. A wake attempt records its
completion time per backend (success or failure, at the end of the
attempt). A request that finds the backend still down — after the
ordinary reachability probe and the existing per-backend wake lock —
within one wake timeout of that completion does not start another
wake. It fails promptly (502 through the normal route) instead of
re-sending magic packets and re-probing for up to `wake_timeout`.
Concurrent requests still share one in-flight wake through the
lock; when that wake succeeds they probe the backend up and
proceed normally. A backend with no recent attempt — a genuinely
cold one — wakes exactly as before.

32.2 Service-down skip. An upstream 5xx (recorded as a routing
failure in section 8) is evidence the machine is up and only its
service is unhealthy. The failure tracker retains that
service-down observation for the failure window (the current
mode's `failure_window_sec` when it declares an auto policy, else
the 90 s default). While the observation holds, the wake path
sends no magic packet — both for on-demand wakes and for
wake-ahead — because the packet cannot help a machine already
awake; the section 26 failure penalty steers auto traffic away
instead. The observation expires with the window, after which a
down backend is wakeable again. Wake-ahead still never starts a
cooldown: it does not wait, and the first request after a switch
must still be able to drive the ordinary wake path.

32.3 Reused probe client. Reachability probes in the wake path use
reusable bounded HTTP clients rather than constructing a fresh
client per request and per poll iteration. The proxy client
remains unbounded (invariant 2).

32.4 Tests. A cold backend wakes; a repeat request inside the
cooldown returns without another magic packet or a full wake wait;
the cooldown expires and the next request wakes again; a
service-down observation suppresses magic packets for both
on-demand and wake-ahead wakes and expires with the window; and a
just-woken backend that is answering is reported up promptly.

---

## 33. Auto decision metrics — `GET /metrics` (specified and built 2026-12-13)

Motivation (audit finding #6): the AUTO and SHADOW log lines already
carry every per-decision term, the chosen factor, and the failure
factor, but there was no aggregate — steering-agreement rate, penalty
state, and decision latency could only be recovered by grepping the
log. Scorer tuning (audit items #2 and #5) needs those aggregates.

33.1 Recording. A single in-memory ring holds the most recent 500 auto
decisions and resets on restart, like the activity feed. It records no
request bodies and never influences routing. Each live AUTO verdict and
each SHADOW verdict appends one record carrying the chosen (or would-be)
backend and model, every candidate with its score terms, the winner's
failure term, the scorer latency, and whether the policy agreed with
the route. In shadow, agreement means the would-be backend equals the
actual Resolve backend (a policy that declines to choose — pin,
pass-through, or no candidate — counts as agreement, because it keeps
the actual route). In live steering, agreement means the policy kept
the pre-steering route rather than steering.

33.2 Endpoint. `GET /metrics` returns, read-only and computed from the
ring plus the failure tracker:

```json
{
  "recent_decisions": 37,
  "steering_agreements": 30,
  "steering_disagreements": 7,
  "steering_agreement_rate": 0.8108,
  "steered_decisions": 7,
  "avg_decision_latency_ms": 0.42,
  "chosen_backends": {"Anton": 20, "Jarvis": 17},
  "failure_penalties": {
    "Anton": {"penalty_sec": 0, "recent_failures": 0,
              "service_down": false, "failure_window_s": 90,
              "failure_penalty_s": 120},
    "Jarvis": {"penalty_sec": 60, "recent_failures": 1,
               "service_down": false, "failure_window_s": 90,
               "failure_penalty_s": 120}
  }
}
```

The agreement rate is `0` when the ring is empty.
`failure_penalties` holds the current decayed penalty and contributing
count for every configured backend, computed with the current mode's
`failure_window_sec` / `failure_penalty_sec` when it declares an auto
policy, else the config's auto policy, else the documented 90 s / 120 s
defaults — the same knobs the scorer and wake path use. The endpoint
follows `/health`: it is open like the health probe, not part of the
`/admin/*` token surface.

33.3 Tests. The ring is bounded; the agreement rate and average latency
aggregate correctly; the penalty state reports the decayed value,
count, and service-down observation; and the endpoint returns the
documented shape.
