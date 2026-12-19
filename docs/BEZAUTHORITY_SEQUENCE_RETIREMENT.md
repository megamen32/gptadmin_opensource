# BezAuthority 1260: sequenced executor receipts

The current executor may reclaim an acknowledged completed record once its
replay window expires. A later request presenting that opaque key can be
admitted as new. Do not silently change this legacy contract: keep new
semantics behind an explicit, negotiated capability.

## Sequenced admission contract

- Bind a positive sequence to a verified client stream and executor identity,
  an existing authorization lineage, a client operation ID, and the complete
  invocation fingerprint. Different streams, principals or executors must
  remain separate. Authorize the action and receipt visibility again on every
  delivery. A supplied sequence or operation ID never grants authority.
- Preserve the original sequence and ID on re-delivery. A matching live
  record returns the usual in-flight or completed receipt; the same sequence
  with different identity or invocation is rejected. An exactly retired
  sequence yields `TOO_OLD`, without any action or receipt disclosure.
- A retired sequence above an unseen earlier one cannot retire the gap.
  Track a persistent contiguous retirement floor plus exact bounded sparse
  ranges. Use the same stream shard and atomic commit for updating that
  state and evicting the corresponding receipt. If sparse capacity is full,
  retain the receipt and refuse unsafe eviction or new work; never advance
  a floor through missing sequences to reclaim capacity.
- Only a known terminal, acknowledged operation may enter retirement after
  its replay window. Never retire unacknowledged, running or ambiguous
  operations as if they were completed. The old unknown-outcome behavior
  remains fail-closed.
- A mixed fleet or downgrade must not route a sequenced request to an
  executor that cannot negotiate and transactionally persist the new
  format. Simply injecting a new optional field into an old ignored
  envelope is unsafe; client/hub capability detection must fail closed.
- Do not collapse separately issued grants by removing the existing
  authorization lineage from the key. If reissuance is explicitly approved
  to continue an old lineage, prove the association node-side before
  reusing receipts. OAuth refresh of an existing lineage is distinct from
  creation of a sibling grant.

## Native wire (opt-in)

The Hub flag is `GPTADMIN_OPERATION_SEQUENCE_V1=1`; the executor flag
is `SHELLMCP_OPERATION_SEQUENCE_V1=1`. Both default off. A v1 executor
advertises its capability inside its authenticated durable queue poll.
A job waits if its worker has not opted in or the executor identity changed.

Use the native ShellMCP endpoint and ordinary `tools/call` for `shell_exec`.
Set the following request parameters with a stable client operation ID and a
positive canonical decimal sequence (not a JSON number):

```json
{
  "name": "shell_exec",
  "_meta": {
    "com.gptadmin/operationID": "an-operation-id-issued-before-send",
    "com.gptadmin/operationSequence": "9007199254740993"
  },
  "arguments": {
    "com.gptadmin/sequencedArguments": { "cmd": "printf harmless" }
  }
}
```

The wrapper intentionally provides no executable legacy `cmd` or `argv`
at the outer level. An older Hub that ignores the metadata fails its native
argument validation instead of admitting the command. The new Hub unwraps
before checking existing authorization and computes the stream from existing
OAuth claims and the verified executor pin. No client-supplied scope is used.
Native shell requests without sequence metadata and wrapper retain their exact
legacy path. On supported Linux installations the explicitly configured
detached worker binds to the same sequence shard; its encrypted files use a
separate private worker directory. Worker directory compaction is unchanged. Code Mode, offline and staged local-drain compatibility do not
activate sequence mode. Deferred legacy approval tasks do not carry the v1
envelope; any explicit approval must stay on the original request.

The executor stores sequenced operations and exact retirement data in a
separate `sequence-v1` shard directory. Receipt removal and the new watermark
are one existing locked shard replacement. Legacy records never use this
directory or change their replay-window behavior. Each sequenced shard can
retain 32 stream floor records with up to 64 disjoint ranges each. When a
retirement would exceed its bound, the completed receipt is kept instead of
forgetting a sequence.

## Evidence and remaining gates

The pure retirement planner verifies exact serialization, noncontiguous
arrivals, capacity, every ordering of six sequences, invalid persisted
ranges and the uint64 boundary. Executor fixture tests verify a known
retired request remains `TOO_OLD` after restart, unseen earlier work can
execute, and a second operation on the same live sequence does not run. The
storage-failure fixture refuses admission with no effect. This is not a
power-loss or filesystem crash-atomicity simulation.

Keep flags off until the client supplies durable stream-scoped sequences and
all required ingress/executor paths have passed mixed-version and restart
acceptance. This change does not add automatic retries or new authorization
lineages, or install sequence support in BezHarness.

### Executor admission pin (opt-in)

The Hub also requires a private deployment allowlist:
`GPTADMIN_OPERATION_SEQUENCE_EXECUTOR_PINS` = a JSON object mapping canonical
`shell:<name>` targets to the full `h…` enrolled machine identity. Missing or
malformed configuration does not enable any route. The configured identity
comes from existing owner-verified enrollment; a URL, a bearer token, a request
field, or a matching display name cannot substitute for it. The Hub compares
the allowlist against the selected current membership/local enrollment and
freezes that comparison through durable enqueue. Unverified or repinned routes
return an unexecuted refusal with no pin values and no fallback.

Repinning is not transparent recovery. Keep the same pin configuration on
every eligible admitting Hub and settle outstanding identities before an
operator moves the route. This is a private node-side gate only; it is not
a client-facing attestation or capability exchange. BezHarness still cannot
enable sequence-v1 in production until a trustworthy executor proof can be
bound to command admission. No new automatic enrollment is introduced.

### Bound admission handoff (prototype, disabled)

A future BezHarness client uses the same normal authorized MCP shell call, with
`com.gptadmin/sequenceAdmissionBinding` as a non-secret opaque selector in
`_meta` and `com.gptadmin/boundSequencedArguments` as the sole argument wrapper.
An older sequence-aware Hub recognizes neither the wrapper nor executable
arguments in it and rejects the call, rather than silently ignoring the
selector and executing it. No standalone proof endpoint or extra handshake is
exposed. The selector confers no authority: ordinary authentication and ACLs
still apply. The selected owner-enrolled physical identity and OAuth subject,
client, and connection lineage must match the immutable deployment record
before queue admission and at offer. Only the internal selector is persisted;
it is not sent to workers or returned in errors.

There is intentionally no production source for these records. Supplying a
selector without an authoritative snapshot is refused. Enablement needs an
authorized, durable and uniform source of immutable mappings across admitting
Hub replicas and restarts, disallowing reassignment of an old selector, plus
fleet fencing against an old queue owner restoring pending bound jobs. Neither
a mutable environment mapping nor a route check before the operation is proof
of that invariant. The isolated fixture injects one trusted record; it does not
provision production or demonstrate a deployed cross-repo client connection.

The persisted selector is additive metadata, not a storage compatibility
barrier. Older readers ignore unknown fields. Before enabling bound admission,
verify that every active owner and every eligible failover, recovery, or
restore owner enforces the binding on offer. If ownership compatibility is
unknown, keep bound admission disabled. Do not rely on an ingress version check
alone.

For downgrade, first stop admitting bound work. Keep compatible owners for
pending work and any backups or snapshots that can restore it, or isolate that
state from incompatible owners. Only then permit an incompatible owner to
read the queue. Do not transform pending bound jobs into unbound jobs or rerun
jobs with uncertain outcomes. This fence does not alter ordinary legacy work,
and this prototype does not establish mixed-version fleet safety.

### Production provisioning gate: prove the complete queue-owner set

The signed ordered roster proves which mesh identities may be coordinator
candidates. It does not record an independently verified installed Hub
artifact or cover paths that can restore queue-bearing state. In
`ordered_ingress.go`, the observations carry owner, write eligibility,
generation and state/receipt digests; admission can settle with a silent
roster member. That is a live routing decision, not an all-owner compatibility
check. In `node_membership.go`, authenticated members report their own build
and capabilities. A heartbeat without a build refreshes the lease without
clearing the stored build, so a fresh membership lease is not fresh build
evidence. The backup/restore CLI verifies archive integrity, not the
compatibility of the binary that later opens restored queue state.

Before production enablement, require a trusted deployment inventory that
closes the eligible queue-owner set for the specific state domain. It must
include each current and promotable owner, plus each recovery, rollback or
offline restore path that can open current or retained queue state. For
each eligible owner, independently verify its pinned identity, exact
installed Hub artifact and tested support for enforcing bound admission on
queue offer. Record when that evidence expires and tie it to the authority
generation and owner set being enabled. Refuse on missing, stale, changed,
unreachable or incompatible owners unless an authoritative fence already
prevents those owners from reading or offering this queue. Never treat a
heartbeat, a green ingress response, or a release label as substitution.

The deployment/restore authority must enforce that fence on startup,
promotion and restore, before a queue becomes readable or offerable. A new
owner, image, authority generation or restored snapshot invalidates previous
evidence and requires a fresh check. Retain the fence for compatible readers
or isolate every retained backup/snapshot with pending bound work. Until the
inventory and enforcement exist, keep bound admission disabled; no runtime
provider can be built from the current roster and heartbeats alone.

The separate BezHarness leaf `bc6daee7a` with test driver `a8834374b`
normalizes the bound route's result to the existing workflow-visible shape.
In an isolated cross-repo run, both actual worker exits (0 and 7) produced
the same full normalized JSON after a deliberately dropped reply and a
client restart. The worker ran once, the operation ID and sequence did not
change, and an executor repin was refused without executing again. All 17
filtered Relay tests passed. This checks visible schema and result shape,
not the token count of any actual model call, and enables nothing in production.

A follow-up ran the same native Go/Rust loopback again with an offline
tokenizer on the synthetic output. After the Rust driver compared the full
recovered JSON value to the legacy projection, the measurement serialized
that value as UTF-8 JSON with sorted keys and no optional whitespace.
With tiktoken 0.14.0, both paths used 72 tokens with `cl100k_base` and 71
with `o200k_base`, at exit 0 (236 bytes) and exit 7 (237 bytes). No
transport metadata is included in this projection. The tested addition is
zero tokens for these two results, not a provider, prompt, context-window,
or billing measurement. The test only contacted loopback; the tokenizer
used preverified local vocabulary files and could not download while
handling the result.
