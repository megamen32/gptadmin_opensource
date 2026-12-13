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

## Listener duplication experiment — continuity not proven

On a disposable network namespace, `pidfd_getfd` duplicated the actual 1238
dual-stack listening socket before the old Node stopped. The same socket was
passed to the candidate and then to 1238 during rollback. Both guards and the
native serialization lock remained held; the independent mesh observers kept
the same coordinator. The experiment used continuous authenticated direct
IPv4/IPv6 clients with one submission per generated write, not a proxy or
automatic replay. After a 14-second activation delay the candidate answered;
the 1238 rollback subsequently answered and restored the checked helpers and
auth state. These observations establish that the TCP bind gap can be avoided,
not that requests are continuously available.

During the phase labelled `drain`, the clients observed 2365 successful
responses, 2350 application denials and 56 transport errors. Totals combine
reads and writes and include shutdown and delayed startup; the fixture does
not establish a per-write durable reconciliation ledger or prove that an
unknown write was not applied. During rollback, clients were paused by the
fixture; established HTTP connections were closed. Therefore neither
continuous service nor exactly-once writes is proven.

A separate local kernel probe showed the duplicated listener remains bound
after its original owner exits, but closing the last duplicate causes new
connections to fail with `ECONNREFUSED`. A durable independent socket owner
must be established before the old process exits, survive its own restart,
and preserve or safely fence in-flight connections. A simple duplicate held by
one process does not satisfy intermediary failure. This experiment used root
`pidfd_getfd` against its own child in isolation; production permissions,
systemd ownership, listener identity race, cgroup lifetime and recovery were
not established. Do not deploy this experimental approach from the fixture.

## Independent ingress fence (isolated negative acceptance test)

Build `tests/e2e/node/ingress.go` as `ingress` alongside the QA candidate.
Run the same `native_update.py` isolated pair with `--ingress --fail`.
The test deliberately exits nonzero on any failed normal request, even if
the upgrade, rollback and ledger checks succeed. The one-second read probes
are separate deadline controls. No production networking is configured.

The supervisor keeps a distinct dual-stack listener open across HTTP worker
death. In the writer namespace an atomic nftables prerouting rule redirects
new flows to that listener on two disposable service addresses. Clients on
the isolated LAN continue using the same address and port. The internal
management address, native mesh and executor callbacks stay on their original
paths. Established flows from before the rule are deliberately retained.
An exclusive fence waits for forwarded HTTP handlers to return before drain;
the next worker starts fenced. The gate opens only after authenticated Node
verification, observer checks and guard checks. No request is reissued. A
separate stream submits new calls without waiting for earlier responses.

Each create uses a unique port across all clients. The oracle compares the
multiset of `(port, response id)` against every `expose_route` record in the
writer's isolated `ordered-control.json` after rollback. A write with no
receipt but a stored grant fails the comparison, as does a missing grant or
an additional grant for the same port. This checks persistent grant effects,
not arbitrary executor side effects or recovery from a machine crash.

The initial redirection without prior connection tracking reset all four
legacy flows **before** drain. Reusing the broken Python clients then produced
local `CannotSendRequest` exceptions; these are not server responses. The
next run stopped the persistent streams on transport failure and included
open-loop arrivals. Its 97 acknowledged creates matched 97 durable grants;
49 failed creates had zero effects. Killing the fenced worker disconnected
95 requests already accepted by that process. Connections initiated during
its absence completed on the candidate. Both one-second deadline controls
timed out, while 28 independent requests initiated during delayed activation
completed on the candidate. The longest response took 56.63 seconds. These
are separate failure classes; the old aggregate of 56 transport errors does
not have enough information for retrospective attribution.

### Final result: initial SYN only, tracking active before legacy connections

The four original connections completed authenticated requests after the
route changed. On those same connections 1238 served 294 reads during drain
but rejected 147 IPv4 and 147 IPv6 writes with HTTP 503 `node is draining;
retry after drain completes`. All four subsequently reported broken pipes
after 1238 exited. Changing the route for new flows cannot change which HTTP
server owns an established TCP stream. This build's non-activated listener
has no supported handoff endpoint (412), and listener activation alone would
still not transfer the accepted streams or their HTTP parser state.

SIGKILL of the fenced intermediary disconnected 95 accepted requests (87
independent arrivals and eight sequential clients). Six new requests begun
during its absence completed on the candidate. Both one-second read controls
expired; 14 reads and 14 writes arriving during delay completed on candidate.
During rollback drain, 45 independent reads and 45 writes completed after
restoration, as did all four candidate keep-alive streams and four fresh
client streams. Maximum observed latency was 56.89 seconds. This is queuing,
not continuous application service. The supervisor survived; losing it or
killing the worker mid-commit was not tested.

Of 449 unique write attempts, 106 succeeded with exactly one matching grant
each, 294 were denied and 49 failed at transport with no grant. No retries.
The isolated pair passed guard, serialization, reader, signed coordinator,
package, helper and auth checks through rollback. The continuity assertion
**failed**. Keep this branch out of live recovery. Supporting the first
transition would require cooperation from the already-serving 1238 or its
clients to retire existing streams before drain. Surviving the tested crash
also requires accepted connection ownership outside the failing worker;
preserving only its listening socket is insufficient. Neither change alone
can deliver a successful one-second write while the only admitted writer is
offline for fourteen seconds.

## Closure: cooperative cutover is not admissible before drain

Decision on the evidence at `8e5980bd` (1238 `e478872c`, candidate
`26d72296`): **refuse before drain; retain the existing writer and hold**.
No additional runtime experiment. Two independent prerequisites are missing:

1. **Every direct client must participate.** A configurable client can use a
   stable origin for future connections. There is no common supported 1238
   operation to enumerate all direct callers, acknowledge endpoint migration,
   retire their HTTP/stream connections and prevent reconnection to the old
   endpoint. The embedded executor even derives its own loopback URL from the
   listener (`go-hub/internal/node/node.go`, `run`). `NodeDrainStatus` counts
   submissions, callbacks, unfinished executions and outbox work, not open
   streams; `ReadyToStop` requires drain already active. A quiet socket sample
   cannot exclude a reconnecting client after a crash. Client owners would
   need an enforced stable endpoint and a complete retirement barrier for
   legacy routes, including restart behavior, before any zero-stream claim.
2. **The authority must support an exclusive online transfer.** The same auth
   directory is exclusively locked by `auth_snapshot.go` on both revisions.
   `canary_environment` uses unrelated state and identity and the canary exits.
   A separate enrolled reader can warm up, but `reconcileOrderedAuthority`
   requires local coordinator ownership; `gptadmin-update-peer.admit` pins
   both the existing writer and the nonwritable reader. The legacy
   `scripts/gptadmin_handover_local.sh` switches standalone Hub upstreams and
   sleeps; it supplies neither Node admission nor a fencing receipt.
   [Offline handoff](../AUTHORITY_HANDOFF.md) requires stopped/fenced services.
   [Ordered mesh](../ORDERED_MESH.md) explicitly distinguishes ingress checks
   from durable exclusion. A planned transfer would require a durable epoch or
   exclusive lease enforced by **both** writers at commit, a confirmed state
   boundary and restart fencing. An unchanged 1238 cannot acquire those
   guarantees from a candidate-only change.

On missing acknowledgements, ambiguous ownership, or a crash during transfer,
do not promote on timeout or replay an uncertain write. The prior worker crash
lost accepted requests; the one-second read controls expired. Neither proves
a writer crash was tested. Failure detection (default three missed two-second
probes) is not a one-second availability contract. No listener retry, role
change, held update or live switch is part of this closure.

## Writer connection inventory — 2026-12-13, 15:12 UTC

Live `/version` and `/healthz`: the dedicated HTTPS origin reports 1238,
ordered writer, writable. Server-100 loopback port 19001 reports 1243,
ordered reader, not writable, naming exactly that writer. Both report
fresh roster membership and `meshd`. This is not a transfer receipt.

The earlier authenticated fixed-target execution is historical. This session
has no enrolled GPTAdmin MCP binding. An unauthenticated `tools/list` at
`https://quorum44-node.bezrabotnyi.com/server/shell-node-44/mcp` returned
HTTP 401 (Bearer challenge). The previous 16 IPv4 and two IPv6 connections
are an old snapshot, **not** a current count or 18 distinct clients. A local
node-100 established-socket sample to the writer's LAN port returned zero;
it misses short calls, alternate routes and all other hosts.

| Class | Verified route or reconnect behavior | Retirement requirement |
|---|---|---|
| Server-100 nginx, fixed origin | Enabled `gptadmin-quorum-peers` proxies HTTP/1.1 directly to 44:9001, read timeout 3600s. | Account for upgraded and in-flight requests on every worker, including old generations. Preserve physical administration. |
| Server-100 nginx, shared origin | `mcp.bezrabotnyi.com.conf` uses `gptadmin_hub_active`: local 19001 first, 44:9001 backup. `max_fails=1`, failure windows 1s/10s. | Verify writer admission on both versions first; upstream availability is not authority. Never replay an uncertain write. |
| HAOS recovery ingress | Recovery-plane source `haproxy.cfg` and `add_gptadmin_ingress.py` specify the independent fixed-origin backend `be_quorum44` to 44:9001 with checks. Deployed HAOS session counts unknown. | Obtain independent backend retirement and restart acknowledgement; nginx alone cannot cover HAOS. |
| Enrolled Node | 1238 `node_membership.go` and `node_conn.go`: writer URL/seed and optional physical pin, membership refresh and WebSocket redial with 5–60s backoff. Heartbeat defaults to 30s. Actual overrides unknown. | Validate advertised destination, pin, peer identity, fresh heartbeat and new connection after restart. Redial does not attest that old streams have ended. |
| Embedded executor | 1238 `internal/node/node.go` sets the local Hub URL from the listener port and loopback. | Track callbacks and outbox separately; no external endpoint switch via client DNS. |
| Other direct callers | Family counts do not identify MCP, browser, monitoring, automation or peer clients. Their presence, routes and retry policies cannot be inferred. | Require client-owner configuration and restart acknowledgements or enforce old-route exclusion; a quiet interval does not establish completeness. |

**Least missing observation:** attach the already-authorized fixed-target
client to this session or supply its operator-produced, redacted readback:
timestamp, Node build, counts by family/state and local/proxy/peer/unknown
class for the Node port, plus non-secret route mode, pin-present flag and
reconnect settings. No owner inventory rights or raw credentials needed for
these aggregates. In 1238 `system_inspect` only lists directories or reads
permitted files, and `system_resource_summary` has no socket counters. Use
an approved aggregate report or an already-permitted read-only diagnostic
through the fixed target. Even that cannot name every unmanaged client.

**Positive acceptance:** while the old writer serves, require coverage of all
ingresses and direct reconnects, durable exclusion of new legacy flows and
zero old streams after in-flight completion. Then require an up-to-date
successor and a durable exclusive transfer enforced by both generations at
commit, including old-process restart and rollback. Prove worker loss,
writer crash, application deadlines and reconciliation of ambiguous writes.
No observed class supplies the whole protocol. Server-100 can independently
validate route classification, client restart acknowledgements and bounded
non-replay tests in isolation. Do not enable mixed-version writer routing,
drain 44, or retry the held update on this evidence.

## Client redial acceptance and prior invocation metadata

The earlier successful fixed-target run from node-100 used the Python
`scripts/live_canary_native.py` **`native_rpc`** interface, native MCP
`2026-07-28`, with `io.modelcontextprotocol/clientInfo.name` explicitly
set to **`gptadmin-native-read`**. The call used `tools/call` (`shell_exec`)
and `tasks/get` on the fixed node-44 route above. The client label is not
an OAuth identity, a grant, or an installed executable. No configured client
with this name is exposed in the session. Attach the existing authenticated
GPTAdmin MCP connection for `shell:node-44` to this session's tool catalog
via the original operator's integration, or have that client return only the
aggregate report above. Do not create a new binding by copying the label.
No live request was made for this metadata check.

Run `tests/e2e/node/ordered_mesh.py READER MESH_BIN_DIR --member-recovery
--ws-recovery --reconnect-only --routing-writer WRITER` with absolute paths
inside a fresh network namespace and private TMPDIR. Both runs used the
1238 writer and mesh tools (`e478872c`), first with a 1238 reader and then
the verified 1243 reader (`85c7d95d`). Fixture heartbeat is one second.
Both passed a cut during an accepted command and a sticky TLS route returning
503 from the reader. The enrolled client redialed automatically; each run
verified six distinct shell executions and three fixture child invocations
exactly once by nonce markers, including original task readback after both
faults. The same processes stayed up and the original coordinator and
read-only reader were confirmed at the end. No Node replacement or promotion.
This verifies reconnect through an unchanged origin, not endpoint migration,
retirement of unrelated direct streams, short deadlines or writer transfer.

## Writer crash with an outstanding native task — 2026-12-13

`ordered_mesh.py --member-recovery --ws-recovery --upgrade-from OLD
--writer-crash` runs the real 1238 writer (`e478872c`) and packaged 1243
candidate (`85c7d95d`) with independent mesh daemons in a private network
namespace. A real accepted task was held inside the enrolled reader while the
writer was killed; the task was not resubmitted. A 1243 contender on another
port but the same writer state exited nonzero while 1238 was still running;
1238 continued to execute a fresh writer-targeted request. This is a local
same-state exclusion observation, not a distributed epoch proof.

After the writer crash, new authenticated native MCP writes experienced:

| Isolated route | Outcome |
| --- | --- |
| Shared TLS ingress, routed to reader | Application denial: writer executor stale |
| Fixed writer TLS ingress | HTTP 502 |
| Direct reader TLS ingress | Application denial: writer executor stale |
| Reader-side staged nginx ingress | HTTP 502 |

The signed coordinator remained the original writer and the reader's auth
state remained read-only. Starting the 1243 process on the original writer's
state and reattaching the reader succeeded, but the first new writer-targeted
operation was denied as stale. The in-flight reader-side command finished once;
its original native task receipt and an older task receipt were read after
reattachment. Following a stop and rollback to 1238, a fresh writer-targeted
write completed. The nine unique write attempts matched exactly four ordered
nonce effects: three before the crash and one after rollback; each denied or
HTTP-failed attempt had zero effects. The ledger was checked after every call.
No operation was retried.

This is **negative continuity evidence**, not a safe handoff implementation:
the 1238 process crashed before 1243 took ownership; there was no overlapping
serving writer and no uninterrupted write availability. It does not prove a
distributed exclusive authority epoch, arbitrary accepted writer-side command
recovery, coordinator crash, all routes, IPv6, or timing guarantees. In an
earlier run the first post-rollback write was also denied as stale, showing
that immediate recovery cannot be assumed. The installed updater, production
services and held release were not touched. The earlier ingress/crash evidence
and no-live-cutover decision remain in force.

### Writer-owned operation and authority-store limit

In a further isolated run, an additional native task ran on the 1238 writer
itself. It wrote one nonce and waited for release before the writer was killed.
After the 1243 candidate reattached the enrolled reader, `tasks/get` for that
original writer-owned task returned RPC error `-32002`; the observed nonce count
was one and its completion marker was absent at that observation. No replay
was attempted. The separate reader-owned task did complete once and its
original receipt was recovered. Of nine additional writer-targeted write calls,
three succeeded before the crash and six were denied or failed, with exactly
three matching ledger entries. In this run the first post-rollback write was
also denied. The writer-owned receipt was not checked after the rollback, so
the observation does not establish its eventual outcome.

The supported online transfer prerequisite is absent on both the unmodified
1238 writer and this staged code: the local auth runtime `flock` prevents two
same-state processes, but it transfers neither accepted operations nor a
distributed, durable writer epoch. `commitOrderedChanges` checks an observed
coordinator and then invokes `OrderedLwwStore.ApplyBatch`; that store serializes
its own local mutex and writes LWW records, without a compare-and-swap against
an independently enforced authority epoch in the same commit. A candidate-only
fence cannot constrain a running unmodified 1238 process. Implementing a safe
staged transfer therefore first requires an authority resource that both
generations must consult atomically at commit, durable transfer and crash
reconciliation, plus a controlled migration of old clients/connections. Until
1238 is cooperatively upgraded or isolated by an independently enforced fence,
the old version cannot participate in a zero-interruption exclusive transfer.
No such mechanism was implemented or enabled by this test.

## Reader-first staged replacement: initial isolated observation

On 2026-12-13 an isolated, signed two-node ordered mesh used a writer built
from 1238 (`e478872c`) and the packaged 1243 reader (`85c7d95d`), with the
packaged `meshd` and TLS ingress. Native authenticated MCP `ro` and writer
`shell_exec` calls continued while the reader process was replaced and then
rolled back. Both windows contained successful reads and writes; the same
writer PID and coordinator were observed after each. Every one of 34
acknowledged writes matched the writer's nonce ledger exactly once. A new
enrolled-reader task also completed after rollback. A request failure would
fail the test rather than be retried.

Adjacent reader builds compiled from 1239 (`158a1259`) and 1242 (`809f4636`)
also passed the same writer-1238 reader upgrade and rollback path: their ledgers
matched 33 and 37 acknowledged writes respectively, and each original accepted
reader task remained readable after rollback. These use 1243 mesh binaries;
they do not exercise alternate mesh-daemon versions.
The strengthened 1238-to-1243 run repeated the path with exact `/proc` image
checks, explicit writer/reader state checks and retained-task readback: 28
acknowledged writes matched its ledger. Writer continuity during its own
replacement is still not established.
In a subsequent isolated run the 1243 reader was killed before rolling back
to 1238. The original task receipt and a new reader task were available after
reconnect, and 31 writer-side writes matched their ledger without retries.
The writer and coordinator were not failed in this scenario.

This is the reader-only portion of a staged rollout: it deliberately keeps the
1238 writer, its state and its listener unchanged. It does not show uninterrupted
traffic during a writer replacement, prove failure timing bounds, or certify any
live cutover. The older writer's admission incompatibility and the writer
transfer/retirement gaps above remain. The test drives one TLS client ingress,
not every public, fixed-target, IPv4/IPv6 or direct-reader route. The reader was
intentionally stopped, so this is not uninterrupted availability of operations
targeted to that reader.
