# Native secret masking

The unified Node uses its own encrypted GPTAdmin secret store. The Hub builds
an in-process filter from ready records without consuming them. The embedded
Shell gets filtering functions, not a list, credentials or a network service.
It also matches the current task's existing protected inputs, including values
retired by single-use resolution. No public lookup API is added.

An authenticated read displays `<secret:LABEL>` only if the existing
`secret_status` tool is allowed and returns `ready` for that exact opaque
reference to that caller. LABEL is the secret's name when it is a plain label
(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`) and no other secret the caller can see has
the same name (case-insensitive); otherwise it is the secret's ref. This
delegates legacy, profile and shared visibility to the store's current policy.
Otherwise the marker is `<secret:hidden>`. Receipts written by older hubs
(`<redacted:secret:gptmask_…>`, `<redacted:secret:hidden>`) render in the same
form. Audit and operational logs never request IDs.

Agents write a mark back as it is, for example `<secret:router-admin>`.
In `shell_exec`, a mark in `cmd` or `argv` (and in `stdin` for the mcp.sh helper) becomes
a reference to an environment variable `GPTADMIN_MARK_n` filled from the
secret, so the value never appears in the command text, job, audit or approval.
An `env` value that is exactly one mark moves to `secret_env` under the same name; a mark inside longer text in `env`, or in other `stdin`, stays text and is listed in `secret_notes`, which says to pass it with `secret_env` instead.
Marks left as text (in comments, here-documents, on Windows executors, or
`<secret:hidden>`) are listed in `secret_notes`. Job views show the caller's `cmd`, `argv` and `env` with the marks, never the rewritten form. In other tools, a string that is
exactly one mark, or one mark after `Bearer `, `Basic ` or `token `, is replaced;
a mark inside longer text never is. A mark whose secret is scoped to a site is
refused for a URL on another site unless `secret_env` is used explicitly.
A secret made by `generate` is used with marks like any other, and `promote` makes `NAME.new` the current `NAME` while keeping the previous value as `NAME.old`, so later marks for `NAME` use the new value.
Pass `idempotency_key` with `generate` and repeat the call with the same key after a lost answer: it returns the same secret instead of making another one.
Internal receipts use a digest of a random reference, not a password hash.
An ID is resolved again at read time; forgetting a record hides its ID.

## Checked paths

- Local stdout and stderr are filtered independently before spill, tail,
  binary stdout encoding and live NDJSON/SSE publication. A possible prefix
  stays private until a later write or EOF resolves it. Longest match wins.
- Shell MCP replies/errors, embedded outbox, Hub shell/relay receipts, task
  storage and idempotency responses, task reads, root and exposed MCP results,
  and task/resource subscription frames apply the native filter.
- Hub and embedded Shell audit records, and the unified Node's standard Go
  logger during service operation, use hidden references. Input tokens are
  omitted from ingress paths. A missing required record withholds output;
  capture refuses to start when it cannot build the filter.

## Limits

Matching is literal, including multiline text, ordinary JSON escaping and
the additional quoting commonly used by MCP text, plus `stdout_base64`.
It does not detect arbitrary encodings, obfuscation, partial disclosures,
separate fields, separate log records, or values split between streams. Each
shell run captures a start-time snapshot; Hub reads recheck current records.
It cannot scrub past logs, files created directly by a command, independent
executor endpoints or third-party logging. Spool bytes
may carry internal opaque markers, and bounded tails can truncate markers.
Repeated or short values can over-mask unrelated text. Equal values may map
to a hidden ID even if another matching record is visible.

Each snapshot accepts up to 8,192 literal/escaped patterns and 4 MiB of
pattern bytes, with a 64 KiB native value limit. Exceeding the limits fails
closed. Very large replacement expansion can withhold the affected output.
The current implementation decrypts ready records for each snapshot, so cost
increases with store size. This is output hygiene, not a sandbox against
deliberate exfiltration by a program that already has access to a secret.

## Standalone polling executors

When a Hub has a native store (including an empty store that can acquire a
secret during execution), shell jobs are dispatched only to executors that
advertise protected-output support. A standalone executor has no store or
matching oracle. With sealed output it captures in memory and encrypts the
complete result to the issuing Hub. Only the issuer masks and stores readable
output. An overflowing stream keeps `<output withheld>` inline. Without attached
secrets, a complete sealed stream up to `content_source_max_bytes` (8 MiB safety
ceiling per stream) can also be downloaded by an unscoped administrator after
the original machine is verified. Its path is an issuer-local handle, never an
executor filename. The separate non-indexed store uses `content_total_max_bytes`,
`content_max_sources` and `content_ttl_seconds`. Incomplete streams and failed
storage admissions have no download handle. Downloads recheck the current vault
before slicing; a changed snapshot invalidates subsequent chunks. Without sealed
support the protected fallback discards both streams; older executors without
protected-output support keep these jobs queued until upgraded.
Protected jobs using an SSH backend are not started. No vault values or
references are sent to the executor for output matching. Attached inputs are
still sent through the existing authorized execution mechanism.

The polling protocol has no live output transport: it sends process-start
metadata and a final receipt, not stdout/stderr frames. Consequently protected
remote live output cannot be displayed or recovered, even for an authorized
caller. Direct `/exec/live`, `/exec/stream`, and independently exposed Shell
MCP endpoints are not Hub-controlled and do not inherit this protection.
Programs can still write their own files or use their own network access.
Already-running jobs and older Hubs are not retroactively protected. Local
embedded filtering remains available only on the registered local executor
with an in-process filter and receipt handler; access decisions remain those
of `secret_status`, not an additional grant list.

## Keeping a value out of the process list

A mark in a command is safe for output and logs, but a program that takes a
password as an argument still shows it to local users in the process list while
it runs. Prefer standard input. `printf` is a shell builtin, so nothing appears
in the list, and the value passes through any number of SSH hops:

    printf %s <secret:router-admin> | curl --data-urlencode password@- https://router.example/login
    printf '%s\n' <secret:host-admin> | ssh first ssh second 'sudo -S -p "" systemctl restart app'

## Synthetic verification

From `go-hub`, run `go test ./internal/hub ./internal/node -run 'NativeVault|EmbeddedNativeSecret' -count=1`.
The tests use temporary stores, local HTTP listeners and real shell processes.
They exercise the browser form, authenticated MCP, split writes, persisted
errors and restart readback without production credentials.
