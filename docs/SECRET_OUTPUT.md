# Native secret masking

The unified Node uses its own encrypted GPTAdmin secret store. The Hub builds
an in-process filter from ready records without consuming them. The embedded
Shell gets filtering functions, not a list, credentials or a network service.
It also matches the current task's existing protected inputs, including values
retired by single-use resolution. No public lookup API is added.

An authenticated read displays `<redacted:secret:REF>` only if the existing
`secret_status` tool is allowed and returns `ready` for that exact opaque
reference to that caller. This delegates legacy, profile and shared visibility
to the store's current policy. Otherwise the marker is
`<redacted:secret:hidden>`. Audit and operational logs never request IDs.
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

## Synthetic verification

From `go-hub`, run `go test ./internal/hub ./internal/node -run 'NativeVault|EmbeddedNativeSecret' -count=1`.
The tests use temporary stores, local HTTP listeners and real shell processes.
They exercise the browser form, authenticated MCP, split writes, persisted
errors and restart readback without production credentials.
