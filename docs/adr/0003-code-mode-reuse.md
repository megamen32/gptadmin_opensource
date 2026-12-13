# Code Mode: edit history, reusable blocks and checkpoints

2026-12-14 · Accepted design, not a claim about installed versions.

## Decision

Keep the sandbox disposable. Keep selected **data**, not a live interpreter. A failed call must not force an agent to emit a large literal again. Editing a previous command must never repeat an earlier side effect. A saved program is source, not a capability, transaction or suspended execution.

## First slice: recover a large literal after a failed call

For eligible, explicitly opted-in `exec` submissions, keep a short-lived, private, immutable draft before running user code. The caller supplies literal strings separately as a JSON map; the runtime binds them as inert data in that run. The draft includes the source and literal map and survives ordinary syntax and runtime errors. Skip retention when disabled, unscoped, sensitive or over budget. Do not retain source for `ro` in this slice. Failure to retain must not change the original operation's outcome. Return only a short revision handle on eligible failures; never echo source by default. Expose retention status on request.

Proposed wire example (names may follow existing conventions):

```json
{"draft":{"literals":{"T":"…large literal supplied once…"}},"code":"return await mcp.call(target, 'wrong_name', {text:T});"}
```

After the error, an authorized caller can request a bounded excerpt from that exact revision. To correct it, submit **only** a new body and a revision reference:

```json
{"reuse":{"revision":"r1","literals":["T"]},"code":"return await mcp.call('demo','summarize',{text:T})"}
```

Resolve `T` only from the immutable, separately supplied JSON literal map. Never parse or evaluate an old initializer or replay the old script. Bind its original value as data in a fresh sandbox, not the value of a variable mutated during the failed run. Accept only valid, unambiguous binding names and string values; reject invalid or duplicate names, absent values, missing or stale references and unsupported requests before new effects. Never substitute the latest run. QuickJS exposes no usable syntax tree through the existing runtime interface, so extracting declarations from JavaScript is deliberately out of scope.

Drafts use the existing private content store and its configured source, aggregate, count and expiry limits. They are isolated from generic content discovery and search under a separate authenticated principal namespace. A verified OAuth grant binding or node-validated managed connection is required; unbound root clients execute normally but do not retain drafts. Each use rechecks the caller's current permissions. Drafts are local to the storing server: a persisted store can survive a process restart, but a different server does not automatically resolve the reference. When automatic content replication is enabled, skip draft retention rather than replicate private source. Expired, revoked or unavailable drafts are never replayed. A caller can request a bounded source excerpt, retention status, or deletion; a normal request without the opt-in does not retain source.

Excerpt size is additionally bounded by the configured default exec output budget. Requested excerpts above that budget fail rather than being silently clamped.

Sensitive retention screening reuses the configured secret store's output-mask dictionary and rejects recognizable credential patterns and sensitive literal names. This is not a general classifier for every unknown secret; callers must opt in only for non-sensitive data. Detected sensitive input executes unchanged but is not retained.

## Next slices (separately bounded)

1. **Bash-like history.** List recent revisions newest first with outcome, time and size, no bodies. Resolve `last` to an immutable handle within this conversation. Read a range or search within one revision. Edit with `{base, find, replace}` requiring exactly one match and a matching base version. Return a new immutable draft and a bounded diff. No execution on edit, save, inspect or conflict. Explicitly running a whole draft starts at line one; warn about previous calls and unknown outcomes. Prefer a new tail with reused data.
2. **Saved blocks.** Name and version a reviewed draft explicitly. Support list, inspect, replace with expected version, run by pinned revision with JSON arguments, and delete. Never capture credentials, permissions or ambient bindings. Saved blocks outlive transient history only under a distinct explicit retention policy. No cross-user sharing in v1.
3. **Computed values.** Acknowledge `await mcp.checkpoint.save('T', T)` only after a bounded, atomic store succeeds. A later exception must not erase the acknowledged value. Load by exact handle in another run. Support JSON-safe values only; reject lossy conversions, functions, handles and cycles. Prefer existing authorized content references for large derived data. Preserve source permissions and recheck all origins; if provenance cannot be enforced, refuse persistence. No implicit heap snapshots or promise resumption.

## Shared constraints

- Use one authorized resolver for direct MCP and Code Mode. Scope ephemeral history to authenticated principal, stable connection and trusted conversation identity, never just a client label. Where a trusted conversation is unavailable, disable implicit history and use explicit opt-in scoped drafts only. Recheck access after revocation and on every use. Possession of an ID grants nothing. No new authority through `ro` or nested execution.
- Keep source and values out of model-visible catalogs, generic search, audit payloads, errors and logs. Apply existing secret policy before retention; skip sensitive source rather than executing altered masked code. Provide opt-out and deletion. Reuse existing storage controls; validate configurable byte, count and expiry budgets. Evict safely; report expired/unavailable data without rerunning anything. Document process restart and cross-Server behavior.
- Preserve existing execution, output, confirmation and timeout limits on the fully expanded request. Do not auto-retry a failed or ambiguous operation. History failure is not command failure. No second interpreter or service.
- **Discovery:** expose authorized schema and inspect inside Code Mode. Generate optional compact TypeScript signatures from actual schemas, use `unknown` for absent results. Preflight statically resolvable calls when possible, dynamic calls at invocation. On mismatch return a short, authorized correction, never guessed fields. Do not expose hidden tools or attach full schemas to ordinary results.

## Acceptance

Use a real isolated MCP consumer. First submit a large Unicode literal, record one synthetic effect, then fail. Fetch a bounded excerpt and recover the exact literal by reference in a new run. Compare its digest and byte length at the receiver; the effect count must remain one. Measure the original and correction request sizes and model-visible response sizes. Show that no prior globals survive. Exercise concurrent revisions, wrong connection, revoked access, expiry, opt-out, sensitive input, invalid expressions and quotas. Verify an ordinary client without reuse fields still works. For later slices also test ambiguous edits, explicit deletion and checkpoint recovery after an exception.
