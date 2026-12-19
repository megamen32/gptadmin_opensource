# Durable queue capability on an ordered reader

The loopback fixture runs the real standalone ShellMCP runtime with a
disposable enrolled physical identity and a generated bound credential.
A trusted fixture observer view names a different coordinator and reports
the receiving Hub as a fresh roster member and nonwritable ordered reader.

The normal capability request gets HTTP 200 with durable_accept=1 at the
reader. It does not go to the fixture writer and does not lease work. Missing
and wrong credentials, and the fixture's valid but unbound shared Hub
credential, each get HTTP 401. This establishes that the reader role alone
does not explain a rejection of a properly enrolled standalone executor.
The observer state and enrollment are fixture inputs, not evidence about the
production roster or registry.

The installed 1.2.5.0 Hub revision d327c7 and the b403c883 baseline share
identical bodies for requireShell, pendingShellEnrollmentAllowedLocked and
executorOwnsQueueCredentialLocked. On node 88, existing service logs show
an Authorization header on the failed capability request; that is not proof
of the credential or its binding. The production rejection remains
unlocated. Do not repair by accepting the shared credential in place of
the bound credential, changing the requested identity, or bypassing the
reader gate.

If an approved follow-up is necessary, record only a bounded local refusal
stage (shell admission, queue ownership, or forwarded response), the selected
credential class, and HTTP status. Keep the public error generic, and omit
credentials, credential hashes, request queries and response bodies.

### Local refusal signal

The Hub's local service log records `durable_queue_probe_denied` only for
401/403 on the existing durable-capability GET path. The `stage` enum
distinguishes `require_shell`, `queue_ownership` and
`forwarded_response`. The latter reports the reply seen by the forwarding
Hub, not the underlying cause at the destination. `expected_credential`
describes the class selected by the Hub, not a received value or a verdict
on that specific credential. Each stage emits at most one line per Hub
process per minute. Request paths, target IDs, secret material and request
or response bodies are not included. No HTTP status or body changes.
