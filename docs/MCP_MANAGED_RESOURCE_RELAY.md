# Managed child resource subscriptions

This document describes the wire contract for a Herder client of GPTAdmin. It
does not enable Herder automation or grant access to any browser queue. The
child's credential remains in its owning executor; Herder authenticates only to
GPTAdmin with the owner-bound client credential. Resolve the child using the
normal GPTAdmin discovery for that owner and use its `/connection/<slug>/mcp`
endpoint, not `/server/<slug>/mcp`.

## Proposed exact managed descriptor (not released or verified)

The legacy slug above is not an exact owner-bound discovery descriptor. The
proposed replacement is returned only by authenticated full discovery of the
exact canonical target. Its row contains the following shape (placeholder
values are illustrative, not usable credentials):

```json
{"managed_connection":{"target":"mcp:shell:probe:private","endpoint":"/connection/bound.bWNwOnNoZWxsOnByb2JlOnByaXZhdGU/mcp","binding_generation":"<64 lowercase hex characters>"}}
```

Send the generation once in `Gptadmin-Connection-Binding` on every request to
that relative endpoint, including `server/discover`, `subscriptions/listen`,
`resources/read`, and close. Authenticate separately. Never accept an absolute
URL or redirect from the descriptor; do not put the generation in the path,
query, or logs. Missing, stale, swapped, or malformed bindings fail closed;
rediscover using the current authorized credential. The binding is not an
authorization token. Subscribe, verify acknowledgement, then read as below.

This proposal requires real discovery-to-read/listen proof and ingress header
and logging verification before release. It does not change legacy routes or
make `public_mcp_endpoint` an owner-bound descriptor.

For all requests below send `Content-Type: application/json`,
`Accept: application/json, text/event-stream`,
`MCP-Protocol-Version: 2026-07-28`, and `Mcp-Method` matching the JSON-RPC
method. Supply the owner's authorization header through the client's secure
credential facility, never in the request body or a log. The placeholder
`fixture://inbox` is a harmless resource of a test child, not a browser queue.

Use this metadata in each request:

```json
{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"herder","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}
```

`clientInfo` is normally a core SHOULD; this owner-bound route requires it,
the version and capabilities in the listen metadata. No Tasks capability is
needed for a resource-only listener.

1. Send `server/discover`, `resources/list`, or `resources/templates/list`,
   each with the metadata under `params._meta`. Follow each returned
   `nextCursor` by sending it as `params.cursor`; do not assume one page.
2. Register the stream before the initial read:

```json
{"jsonrpc":"2.0","id":"listener-1","method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"herder","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}},"notifications":{"resourceSubscriptions":["fixture://inbox"],"resourcesListChanged":true}}}
```

The first SSE data message is `notifications/subscriptions/acknowledged`.
Inspect `params.notifications`: it contains **only** the URI subscriptions and
list-change flag accepted by the upstream. `_meta` contains
`io.modelcontextprotocol/subscriptionId` equal to `listener-1`. A missing
filter is not a successful subscription to that filter.

3. After the acknowledgement, issue the initial read while continuing to
   consume the stream. Send `Mcp-Method: resources/read` and
   `Mcp-Name: fixture://inbox` with:

```json
{"jsonrpc":"2.0","id":"read-1","method":"resources/read","params":{"uri":"fixture://inbox","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"herder","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}
```

An invalidation can arrive between acknowledgement and read: process it and
read again as needed. `notifications/resources/updated` contains the accepted
URI and the downstream subscription ID; `notifications/resources/list_changed`
is delivered only when that flag was acknowledged. Close the HTTP response
stream to cancel. A disconnect without a graceful completion is a gap: open a
new listener, wait for its acknowledgement, and reconcile with a fresh read.
Clients should retry with bounded exponential backoff and jitter; do not retry
in a tight loop. GPTAdmin also applies a bounded, jittered failure cooldown to
the authorized owner and child before reopening an upstream, rechecking the
current owner, session and credential binding immediately before dialing.
Cancellation does not count as a failure, and a valid upstream acknowledgement
resets the failure count. Failures use 100 ms exponential steps capped at five
seconds with up to 50% jitter; failure records expire after one minute and the
registry holds at most 128 entries. The cooldown has no retained timer or
worker and does not silently reopen a failed stream.
There is no durable replay or exactly-once guarantee.

Current implementation limits: resource streaming is supported only through a
registered local embedded executor with a compatible modern HTTP child; remote
owner forwarding fails closed. Legacy stateless children can retain their read
path but are not represented as a working subscription. The upstream and
per-listener queues are bounded; a slow listener may be disconnected and must
reconcile. Managed connection expiry or credential changes also close a live
stream. Discovery does not advertise an unverified subscribe capability.

## Release handoff, not a release receipt

After the full local fixture and integrated acceptance matrix passes, only the
release manager integrates and publishes. Before rollout record the private
source revision, sanitized public source/build identity, artifact digest and
previous installed artifact. Verify the native controller's installed revision
readback and retain a rollback route and receipt; record an actual rollback
outcome if one was used. Do not equate an HTTP response or process status with
this proof.

On the public owner-bound managed endpoint, use a separately provisioned,
scoped, harmless test child: prove discovery, upstream acknowledgement, mapped
invalidation, subsequent read, cancellation and cleanup. Separately run the
existing Tasks and authorization-denial regressions and a non-mutating check of
the existing full ChatGPT OAuth connection **without changing its grant**.
Exercise the incident workflow where applicable. Record which actual products
and versions were jointly tested; do not call a fixture joint verification.
No live BezBrowser queue, Herder business automation, or private user content
participates in this test.
