# Contextual hints (contextual agent plugins), minimal design

Status: Stage A implemented, 2026-12-08. Source: owner's "Contextual Agent Plugins" spec, cut to the minimum. Configured fallback routes and executor privilege signaling remain follow-up stages.

## Goal
On a matching *failure situation* the hub attaches a short hint (<=300 chars) and a
link to a full SKILL.md. On success nothing is added. No hardcoded `if macOS && offline`
in the core: plugins declare when they apply; the core only normalizes events.

## What exists (origin/main 6c23fe9) and is reused
- Single egress for exec/ro: `code_mode.go` builds `{status, result|error}`; failures go
  through `codeModeFailedWith(code, msg, calls, receipt)`; the receipt keeps
  `target`, `tool`, `status`, `detail`, `http_status`, inner fields.
- Precedent for hints: `slowChildCallHint` -> `next_action`, `shellFailureDetail`.
- Agent OS is already known: ShellMCP heartbeat sends `os` (GOOS); the hub keeps the
  last known value in agent meta even when the agent is offline/stale.
- Agent liveness: `agentLifecycleStatusLocked` -> online/offline/stale.
- Codes that exist: `executor_queue_unavailable` (quorum route), `task_outcome_unknown`,
  `forbidden`, `timeout`, `nonterminal`; shell results carry `timed_out:true`.
- Resources: `gptadmin://startup-instructions` is served by resources/read (server.go ~11767).
- Instruction receipts are ONE digest per caller (profile set) -> not reused as storage;
  reuse only `instructionReceiptKey(r)` (caller identity) and `instructionRepeatWindow`.
- Missing: no `executor_unreachable` / `privilege_unavailable` codes; offline targets
  surface as timeout/nonterminal/queued. ShellMCP `run_as_user:"root"` on a non-root
  ShellMCP runs the command unprivileged with no signal (run.go buildCommand skips root).

## Design
### 1. Event normalization (pure)
`normalizeHintEvent(in hintInput) (event string, ok bool)` where
`hintInput{OuterCode, InnerCode, Tool, TargetKind, AgentStatus, TimedOut, Cmd}`:
- `authorization_denied`: OuterCode `forbidden` or http 401/403 -> returns it, but the
  resolver NEVER matches it (hard rule in core, not plugin config).
- `executor_unreachable`: InnerCode `executor_queue_unavailable`, or outer
  timeout/nonterminal/queued with AgentStatus offline|stale.
- `operation_outcome_unknown`: `task_outcome_unknown` (no hint plugin now; listed so no
  plugin mistakes it for unreachable).
- `privilege_unavailable`: new ShellMCP refusal code (stage B).
- `command_timeout`: shell_exec result with `timed_out:true` (completed call, failed command).
### 2. Plugin format
Agent Plugin 1.0 layout (`plugin.json` + `skills/<name>/SKILL.md`), plus a GPT Admin
sidecar `gptadmin-context.json` (NOT part of the Agent Plugin standard):
```json
{"version":1,"hints":[{"id":"macos-approval/recover","skill":"recover-privileges",
  "when":{"events":["executor_unreachable","privilege_unavailable"],"os":["darwin"]},
  "hint":"<=300 chars"}]}
```
`when` keys (all optional, AND-ed; values OR-ed): `events`, `os`, `tools`,
`command_words` (whole-word match on argv[0]/cmd tokens). No regex, no code, no LLM.
### 3. Where plugins come from
Repo only. Canonical files live next to what they describe; a copy is embedded
(`go:embed`) under `go-hub/internal/hub/context_plugins/<plugin>/` because go:embed
cannot reach outside the module. `tools/sync_context_plugins.py` copies; a Go test
fails on drift. Disable: hub setting `context_hints_disabled` (comma list of plugin
names, existing settings mechanism). No child-MCP self-registration (YAGNI, injection).
### 4. Resolver (pure) + delivery
`resolveHints(event, facts, plugins, disabled) []hint`: filter by event, os, tool,
command_words; stable order; dedupe by id. Delivery: code-mode bridge collects hints
per run; `code_mode.go` adds `"hints":[{id,text,skill_uri}]` to the failed result, and
to a completed result only when a nested call had `timed_out`. Zero work when the
result is ok (the resolver is not called). Repeat suppression: in-memory map
`(instructionReceiptKey, hint id, plugin version) -> lastDelivered`, re-send after
`instructionRepeatWindow`; bounded size; no persistence (a restart may repeat a hint once).
### 5. Full skill (progressive disclosure)
`skill_uri = gptadmin://plugins/<plugin>/skills/<skill>` served by resources/read; NOT
listed in resources/list. For tool-only clients (ChatGPT), hints and matching `search({query})` rows carry a
ready `read` descriptor for the existing `expand` tool. Its static reference is
bound to the caller and exact embedded content, with current authorization checked
on read. It uses no operation-store capacity, so repeated skill discovery cannot
evict execution recovery data. The protocol URI remains available alongside that
descriptor. Optional skill rows use only spare catalog row and byte capacity and
cannot displace tool rows.
Profile safety: a hint fires only on a target the caller already reached; texts name
no hosts, secrets or tools beyond public ones.

## Fallback access routes (owner request 07.12)
Owner keeps backup access to hosts (e.g. Mac M1 from node-100: `ssh -p 2222 user@localhost`)
and is tired of explaining it to every agent. Per-host data, owner-configured, generic core:
- Hub setting `fallback_access` (owner/admin only, existing settings_set path), a JSON
  object `{ "<host>": [{"via":"shell:node-100","command":"ssh -p 2222 user@localhost","note":"reverse tunnel"}] }`.
  Hosts matched by the same name normalization as shell targets (shell:<host>, short ids).
- On `executor_unreachable` for target host H the result gets
  `fallback_routes:[{via,command,note,via_status}]` next to the hints, filtered to routes
  whose `via` target the caller's profile allows (profileAllowsTarget); `via_status`
  from agent lifecycle (online/offline). Empty -> key absent.
- discover/status row of a non-online host also carries `fallback_routes` (same filter),
  so an agent finds it without failing first.
- The macOS Approval hint text says "use fallback_routes if present".
- Config is data, not a plugin; no secrets in it (keys stay on the via host).
- Tests: offline host with route -> route shown; caller whose profile lacks `via` -> not
  shown; online host -> no key; malformed setting -> ignored with a log line, never an error.

## First plugins
A. `extras/os/macos/approval/` (macOS Approval): add `plugin.json`,
`skills/recover-privileges/SKILL.md`, `gptadmin-context.json`; app code untouched,
stays standalone. Hint: "macOS executor unreachable or lacks root. If you have authorized
SSH (e.g. via another host), repair GPT Admin there; for a needed root step run
`~/.local/bin/gptadmin-approve --request --reason ... -- <argv>` (owner Touch ID).
Never after forbidden." Same SKILL.md also copied into `plugins/gptadmin/skills/`
(client-side copy: a dead hub can't deliver hints).
B. `plugins/gptadmin-context/fleet-search/` (owner idea): event `command_timeout`,
`tools:["shell_exec"]`, `command_words:["find","grep","locate"]`. Hint: "Slow
filesystem scan. Use `rg` (respects .gitignore, much faster) on a known path, or GrepMesh
search/find_paths for unknown locations across hosts." Proves the core is not macOS-specific.

## Stages
- Stage A (hub only), implemented in PR #187: normalization, sidecar loader,
  resolver, delivery, dedupe, resource and tool-only reading, search rows,
  two plugins and focused regressions. Configured fallback routes are still planned.
- Stage B (ShellMCP): `run_as_user:"root"` when euid!=0 and `sudo -n true` fails ->
  refuse before execution with code `privilege_unavailable` (executed:false). Today it
  silently runs unprivileged; refusing is safer and gives the event. Separate small PR.
- Stage C (owner, physical): Mac M1 Approval E2E (Touch ID approve/cancel/timeout,
  PAM `sudo_local` check). Ask the owner only at this step.

## Tests (TDD)
Pure: normalization table; resolver table (darwin+unreachable -> approval; linux ->
none; forbidden -> none; disabled -> none; find timeout -> fleet-search; grep success ->
none). Integration: exec on success has no `hints` key (bytes equal before/after);
offline darwin target -> one hint, second call within window -> none; skill URI reads
full SKILL.md; drift test embedded == canonical. Benchmark: resolver with 0 and 200
plugins on a miss (expect < 1 µs / few µs).

## Not doing
Lifecycle UI, child-MCP registration, per-profile plugin binding (hint only on reached
targets is enough now), event bus, LLM selection, perf campaign beyond the benchmark.
