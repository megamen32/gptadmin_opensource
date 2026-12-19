# §10.5 addressed Class A before any leader lookup

Scope: read-through at `93995af954896400088b6e28412c4ed53d15f96e`;
no production changes. The owner's v0.6 §4 defines Class A by a
resource with exactly one executor, the machine itself. Per §10.5 it
operates without Raft; quorum 44/88/100 and
`GPTADMIN_OFFLINE_DURABLE_BEARER` remain for B/C. An idempotent
effect, a local alias or an ordinary shell command is not evidence that
the resource is Class A.

## Existing ordering

* The public handler wraps ingress in `withQuorumAdmission`
  ([server.go](../../go-hub/internal/hub/server.go), around 2252).
  An actual standalone server with no member origin proceeds to its
  normal handler without a quorum handle. The separate controlled
  `TestOrdinaryAddressedMCPStandaloneAdmissionNoCoordinator`
  (`3b2eac43`) observes the genuine local executor accepting an
  ordinary OAuth MCP call, and a different explicitly scoped OAuth
  profile denied. This is a standalone control, not a Class A
  classification test or a mesh routing guarantee.
* In quorum mode, ordinary execution lands after
  `CurrentTerm` and `VerifyLeader` in
  [quorum_runtime.go](../../go-hub/internal/hub/quorum_runtime.go),
  around 436. Limited local/fenced/schema cases follow that
  verification. The local-dispatch helper only considers `/mcp` and
  `/mcp-relay/call{,_mcp_tool}`, not `/server/<alias>/mcp`.
  The early failure-branch call to that helper excludes `/mcp`.
  The rest of the branch resolves `LeaderForwardURL`, then considers
  an owner-local fallback only on `POST /mcp` with pre-existing
  token-class opt-ins, applied authorization, and a pinned local
  executor. This is operation with no known leader, not the absence of
  a leader verification or lookup.
* Once ordinary addressed ingress reaches `serverMCPEndpoint`,
  `mcpAuth`, owner/profile restrictions and the args-aware
  `authorizeToolAction` remain required in their normal path.
  They don't label a resource A. In ordered mode, existing durable
  queue ownership consults the coordinator through
  `executorAuthorityNow` and its poll paths. None is a
  pre-verification trusted A/B/C routing decision.
* The tool effect catalog is explicitly descriptive. The private
  original-command rehearsal disallows quorum/ordered/member
  configuration; its draft Rights verifier rejects ordered tools
  rather than replacing their coordinator. This does not justify
  moving B/C or unknown scope before their normal authority gates.

## Required trusted classifier input

The classifier's facts, not values supplied by the request, should
come from a trusted local resource registration or independently
verified pre-delivered owner state: stable resource ID; exact current
registered action/schema and relevant normalized arguments; affirmative
Class A designation and complete singleton ownership; enrolled physical
executor ID, current approved route, and the same executor available
locally. An alias, caller-selected target/class, idempotency/effect
label, `tools/list` metadata, shell string/argv, bearer alone or an
OAuth profile name cannot establish those facts. The data source must
detect stale, revoked, ambiguous, or replaced bindings, and the exact
authorized resource/action/identity must be rechecked at execution
admission before effects.

Resource routing does not grant authorization. Keep standard MCP
authentication and exact target/tool/argument policy with normal OAuth:
no client-supplied command signature, no custom metadata, no signer
service, and no new permissions inferred from a bearer. If the operation
traverses a pre-delivered signed mesh grant path, verify independent
owner Rights already required there; it is not derived from the
ordinary client credential. B/C and unknown classifications keep
existing authority gates. A local role bit or failure to find a leader
must never substitute for trusted classification.

## Architecture regression to enable once the missing seam exists

Instrument both initial leader verification and forwarding lookup
separately before production routing; do not make disappearance of
network counters alone equal a no-lookup proof. In a disposable
quorum-shaped fixture with no reachable coordinator/writer:

1. Standard authenticated addressed MCP on an owner-pre-registered
   exact Class A resource reaches only its pinned local executor,
   returns the same receipt escrow on subsequent reads, leaves both
   verification/lookup counters at zero, and repeats no effect.
2. Same URL/tool but a different resource, args, or foreign/revoked
   policy cannot enter the A branch. No route accepted solely by a
   public descriptor or caller hint.
3. B/C controls retain existing quorum/opt-in gates and cannot execute
   under the A grant; with unavailable authority they remain
   fail-closed. Unknown or absent classification never selects A.
4. Trigger a harmless injected leader-observer control separately to
   prove the instrumentation can detect both observation points.

Current status is a source-level mismatch, not a green runtime test:
no authoritative resource-scope classification reaches this point.
Do not reorder middleware or install a fake classifier to turn this
matrix green. 1.2.6.1 direct transport/stdio work is out of scope.
