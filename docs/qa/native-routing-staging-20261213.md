# Native routing, private staging — 2026-12-13

Merge `70707e27` contains `c6a9e5ea` and `cbbcfbcf`. No live cutover.

Run `tests/e2e/node/ordered_mesh.py CANDIDATE MESH_BIN_DIR --member-recovery
--routing-writer WRITER` under `sudo unshare -n python3 -B` with absolute paths
and private TMPDIR. Use CANDIDATE for WRITER, then the installed release 1238
binary (`e478872c`) for WRITER. Both used the 1243 mesh tools. Only disposable
identities and state in the fixture; the nodes have separate network namespaces.

* Candidate pair: reader admission 204 and exact writer header. Reader nginx
  selected the writer for `/mcp-relay/call`; successful stdout matched the
  fresh nonce and the writer's network namespace, distinct from the reader.
  Enrolled heartbeat 200, wrong executor identity 403, same credential after
  fixture disable 403. The Go membership lease regression also refused routes
  for mismatched pins, disabled and draining rows.
* Old writer, candidate reader: admission 403. Independent reader rejected
  shell execution with 503; heartbeat 503 without upstream dispatch. This is
  safe refusal, not uninterrupted service. Do not enable the ordered nginx
  fragments until both sides support the protocol. Live nginx still selects
  100 first, with 44 as backup.

## Server-44 cutover is blocked

Read-only inspection used the enrolled HTTPS GPTAdmin fixed shell target on
`quorum44-node.bezrabotnyi.com`. That path reaches the current writer, but
cannot supervise its own replacement. The installed admission helpers on 44
and 100 have identical checksums. They use SSH for the authority stream and
peer observations. Running the updater through MCP still invokes SSH.

1. Require a supported non-SSH admission transport, with a supervisor outside
   the replaced Node, retaining 100's native serialization lock through final
   readback, both voter checks, exact protected package verification and the
   required project/target guards. No direct manager fallback. The unfinished
   manager hold on 100 defers both updates even though 44 has no local hold.
   Reconcile separately under owner authority; do not delete the hold.
2. 44's Node owns `*:9001` directly. No instance socket exists. One sample
   showed 16 IPv4 (including mapped addresses) and 2 IPv6 connections. The
   configured `0.0.0.0` renders an IPv4-only systemd socket. Node accepts
   exactly one inherited descriptor. Rehearse a single dual-stack listener
   (`[::]:9001`, IPv6-only disabled), matching manager checks, both direct
   families and nginx. First transfer from the running process requires a
   separately proven listener handoff or traffic bridge and connection drain;
   socket preparation alone does not transfer a bound port.
3. Keep 44 sole writer. Prove coordinator continuity during Node/meshd
   replacement, including an over-time failure, with continuous direct IPv4,
   IPv6 and shared authenticated traffic. Socket backlog does not preserve
   accepted streams or the mesh lease. Do not rely on election timing.
4. Rehearse `update_socket_controller` and failed activation back to the
   exact retained 1238 binary, compatible manifest, service settings and
   original CPU policy (live parent quota 3 CPUs). Verify old and new binaries
   can adopt the listener, read current state without rewinding it and keep
   the same writer. Pin rollback assets before retention. On uncertain outcome
   preserve holds and receipts. No rollback to 1238 can provide ordered
   admission; retain the prior ingress configuration for that rollback.

These are prerequisites, not a tested deployment procedure. No installed
non-SSH end-to-end update path was established.

## Follow-up: isolated independent update transaction

`tests/e2e/node/native_update.py CANDIDATE PEER HERDER_BRIDGE [--fail]`
uses the network-namespace harness above, the retained 1238 package, and
the pinned Herder v2 binary with a disposable ledger. Build PEER from
`go-hub/cmd/gptadmin-update-peer`. Build the Node under `go-hub` from
`26d72296` with `-ldflags '-X github.com/megamen32/gptadmin/go-hub/internal/hub.GitCommit=26d722969c11c14f073266e95bb74ff235e9abac -X github.com/megamen32/gptadmin/go-hub/internal/hub.BuildVersion=1244'`.
1244 here is a **fixture label**, not a published release. The fixture assembles
a local candidate using the retained support binaries and staged helpers.

The one-shot supervisor in `scripts/native_update_window.py` coordinates
through the signed pair's `meshd` named service `gptadmin-update`. No shell
or remote manager command is accepted. The reader supervisor holds native
serialization and both canonical execution locks. The target holds the
manager lifecycle lock and records an exclusive pending marker. A new window
cannot replay an interrupted switch. Both ends must already have the same
trusted plan and independently supervised daemons. Neither the installed
timer nor the installed authority helper has been replaced on a live host.
Only the helper's local serialization primitive is used by this fixture.

The old binary owns a dual-stack port directly. A second bind fails. Two
existing HTTP connections served requests before and during drain and closed
cooperatively. The supervisor waits for native drain completion and process
exit before binding one dual-stack socket and passing fd 3 via the systemd
activation contract. This is a real inherited socket, not a systemd unit test.
There is a first-bind gap: quiesce direct clients and ingress before stopping
1238. Do not promise continuity for uncooperative connections, requests
arriving in that gap, or timeouts shorter than the activation delay.

The failure run keeps the writer Hub down for fourteen seconds, checks the
same coordinator directly through both live mesh daemons, starts the candidate,
and rejects its acceptance after successful authenticated IPv4/IPv6 reads.
It drains the candidate and restores the original package and four installed
helpers. The rollback comparison covers file content and modes, active auth
slot, generation, writer ID, executor identity, node key and ordered config.
It does not rewind changing logs, task history or replication timestamps.
The reader stays read-only. There is one coordinator, **no serving writer**
during the stopped interval, and no takeover. Live use still requires external
observer ownership, a mapped target, protected verified packages, client drain
and an authorized resolution of the existing hold.

## First-bind traffic and rollback follow-up

The follow-up fixture runs independent authenticated clients for reads and
distinct `expose_service` writes over both IPv4 and IPv6, through the actual
direct listener; it pauses cooperative traffic before drain and resumes it
after candidate and rollback verification. A separate set of four real direct
requests (read and write for each address family) is deliberately submitted
after the old process has stopped and before the first bind. All four receive
transport failures. No failed write is retried. These probes are not synthetic
heartbeats or unauthenticated health checks.

On one delayed-failure run, 44 requests completed before drain, 20 against
the candidate, and 48 after rollback; each phase includes reads and writes on
both families. One already-admitted request completed during drain. Four
direct requests failed in the unbound window. The measured **probe-and-bind
window** was 0.6 ms, excluding process-stop time; the controlled pause was
68.3 seconds including drain and the intentionally injected 14-second delay.
Rollback pause through renewed traffic was 57.1 seconds. These are fixture
measurements, not production latency guarantees. The reader remained read-only,
the signed coordinator stayed unchanged, and both guards held through rollback.

Minimum owner decision before production: either accept a maintenance drain
with a possible brief refusal for uncooperative direct callers and bounded
application pause, or supply an independently deployable traffic bridge for
every existing IPv4 and IPv6 client and authorize testing its cutover. The
present result does not prove zero downtime or a production-ready timer.

### Named-listener regression mapping (56c07686 → 4240fd9a)

- `c2581c71` checks the same connected IPv4 and IPv6 sockets before and
  during drain, then closes them before stopping the writer. `e48ebd07`
  measures authenticated traffic through first bind and rollback. Neither
  transfers an established TCP connection to another process.
- `test_changed_fence_after_drain_preserves_writer_and_blocks_reentry`
  drives `migrate` and the real Go peer over a local Unix socket, substituting
  the mesh delivery envelope and drain callback. The peer must answer with
  supervisor stdin open. Changing the target fence after drain must deny
  the next receipt before stop, leave the original release selected and
  block a second invocation on the pending record.
- The old bridge held requests in its own process; killing it dropped them.
  The native supervisor has no such queue. The guest boot fixture used a
  different journal and reported `ingress=unproven` without restoring that
  bridge. Native recovery blocks replay; this check does not exercise a
  guest reboot or establish automatic recovery.
