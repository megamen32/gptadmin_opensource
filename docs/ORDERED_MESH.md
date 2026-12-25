# Ordered mesh (T11)

`GPTADMIN_MESH_MODE=ordered` is now the default for new installs and upgrades. Set `GPTADMIN_MESH_MODE=raft` to keep the existing Raft path. Ordered startup skips the Raft listener, log, bootstrap and majority admission. Each Hub persists its replica in `GPTADMIN_CONFIG_DIR/ordered-control.json`.

Run mesh-core's `mesh-node` with a domain public key and signed roster listing the nodes as candidates. Use the ordered coordinator role and the mesh defaults (2-second probes, 3 consecutive misses, 10-second return delay). Supply its local atomic status file to GPTAdmin. The observer's coordinator serves control writes. If the file is unavailable or has no coordinator, the local write check allows the write. An observed failure can leave each partition with its own writer.

Set `GPTADMIN_ORDERED_CONFIG_FILE` or supply `ordered.json` under the config directory. The file contains the local mesh public NodeId in `node_id`, the mesh observer path in `status_file`, the existing private HTTPS identity paths (`tls_cert_file`, `tls_key_file`, `tls_ca_file`), and a `peers` array. Each peer supplies its mesh NodeId in `id`, TLS name in `server_name` and private HTTPS origin in `internal_hub_url`. Include the local node. The [record exchange](#record-exchange) carries a changed record to reachable enrolled peers. Records compare by HLC physical time, logical counter, then origin NodeId. Deletes retain a tombstone. Request reservations carry a TTL and partitions may accept duplicate requests. A fresh standalone install may omit this file and starts with a local ordered store. The optional `GPTADMIN_MESH_CORE_SOCKET` service remains disabled when unset.

## First-start migration

On the first ordered start, GPTAdmin imports missing keys from the node's local projections of the old control state. The sequence is enrollment registry, access profiles, membership nodes and grants, `exposures.json` grants plus HMAC/base-domain metadata, and the persisted idempotency reservations with their remaining TTL. Each import receives a fresh HLC record only when that namespace/key is absent, so restarting the process or rerunning the upgrade is safe. A node without a readable local projection starts with an empty replica and learns records through the existing ordered peer digest exchange. The old Raft files are retained for rollback and are not opened by an ordered node.

| Record | Current Raft behavior | Ordered mode |
| --- | --- | --- |
| Executor enrollment | The owner-local baseline includes registry enrollment identity, approval and credential digests. | LWW enrollment per executor. |
| Access policy | The auth bundle carries profiles along with managed token and OAuth client state. | Access profiles replicate per profile ID. |
| Service routes | Exposure grants, base domain and signing material use the exposure authority image with local-file fallback. The owner-local authority allowlist omits this domain. | One record per exposure plus shared exposure settings. |
| Authority | Raft persists election term and voter configuration. The Hub also projects the writer and membership epoch. | mesh-node publishes the local coordinator view. |
| Request keys | Owner-local Raft tracks scoped key, fingerprint, witness, owner, job handle and terminal expiry. | Local reservations use the existing operation transitions with TTL and stay on their Hub. The executor's journal decides a retry. |
| Membership | The Hub separately persists the membership writer image with join grants and node enrollments. | GPTAdmin member and join-grant records replicate by key. The signed roster determines the coordinator candidates. |

Owner-local Raft also carries instruction sets, security settings, WebAuthn credentials, virtual MCP configuration and its baseline checkpoint. The older replicated storage mode additionally replicates task rows, controls, requests, webhook routes and receipts, and secret ingress state. These existing Raft storage modes remain available.

## Public ingress (opt-in)

Use one nginx admission point, not one writer-only LAN port per Node. Both
ports could accept writes during a partition. The operator signs the candidate
roster; each meshd selects its own coordinator by ascending priority then NodeId,
after missed probes and the recovery delay. nginx neither elects nor promotes.
The delay is not an exclusive lease. `/healthz`, a successful TCP dial, a missing
peer, and the generic local readiness check do not confer authority.

The existing loopback `/_gptadmin/ingress-readyz?role=coordinator` asks every
other signed roster member. All upgraded Nodes must have live meshd, fresh
matching status mirrors, initialized auth snapshots, the same coordinator and
exactly one writable owner. A returning owner behind the other generation is
denied. A successful decision returns 204 and `X-GPTAdmin-Writer`.
Only the observation crosses `gptadmin-control`; this lookup has
no user credential. The destination independently checks the expected identity
and its own current admission before processing the original request.

**Three-member admission.** The resolver takes no peer. It reads the signed
roster from `meshd /v1/status`, never the transport peer list, and admits a
writer only when two distinct members agree: the writable member naming itself
and one other member naming it as coordinator. The writer may be the local Node
or any other roster member. A silent member is not waited for once the answers
so far already decide, so one down member adds no delay. Disagreement, a writer
behind the local generation or a node outside the roster returns 403.

`tests/e2e/node/ordered_ingress.py` renders `deploy/ordered-ingress/` for nginx.
Use the map once in `http`, the server fragment in each public server and
the location fragment in place of its public `proxy_pass`. `LOCAL_ADDR` must
be a loopback address and port. Render one map line per member from the signed
roster: the local Node to the loopback address, every other member to an
operator-approved private endpoint; never use a returned address. Preserve
TLS, the existing pause guard, private bootstrap logging, Host, forwarded
headers, Upgrade and streaming settings in both public locations. Override
`X-GPTAdmin-Expected-Writer`, disable upstream retry and strip every client
header and body from the internal subrequest.
Keep direct observer, synchronization, enrollment recovery, local health and
physical executor paths independent. Member heartbeats and control connections
using the public writer URL need the same writer decision as MCP and admin.

Disagreement or loss of either observation prevents shared writes. For MCP,
the relay call endpoint and server inventory, nginx can instead select the
local Node in restricted `independent` mode. The Node checks the actual path,
method and bounded body before normal snapshot, credential and profile checks.
This permits MCP discovery, initialization, tool listings, server inventory and
an argument-free `system_resource_summary` on a pinned local shell. Both OAuth
discovery documents are always served this way, without asking a peer: they are
built from configuration alone. Other calls return 503 before execution. A token that requires online verification
does not gain offline privileges. Install both upgraded Nodes before enabling
the snippets. Never route a failed or uncertain upstream request a second time.

A refusal names its cause. The resolver answers 403 with
`X-GPTAdmin-Writer-Reason` and logs `ordered ingress refused reason=… peer=…`;
the destination fence keeps `detail` and adds `reason`. `peer_unanswered` is a
failure to establish an agreed writer, `coordinator_disagreement` and
`coordinator_in_transition` are views that have not converged, `writer_behind`
and `divergent_authority` are a returning owner behind this reader,
`writer_not_writable` is the routed writer before its own authority is ready.
Log `$gptadmin_writer_reason` beside the request to attribute a 503 window
instead of guessing.

The resolver asks the signed roster, ignoring the legacy fixed `peer` selector.
It retries a failed read of the nominated writer once within the existing witness
deadline, and asks a writer that said nothing again while its budget lasts
(`writer_unanswered`). A conflicting observation is not retried.

A member writes several files when rights change, and a loaded disk can hold
that for seconds. Meanwhile it states the authority being replaced, for routing
only, so neither the coordinator nor the member that owns the entry closes it.
The destination fence still requires the finished commit and waits up to 5
seconds for it before the request runs. A failed commit is neither routed nor
served.

A stopped disk is different: the Hub keeps answering its peers from memory while
every request that needs its state hangs. Each member therefore measures how long
its own state locks have been unavailable. Past 5 seconds a coordinator answers
that it is not writable, so the entry serves the `independent` subset and refuses
the rest at once. Requests that were already inside it wait for the disk, because
their effect is unknown.

Past 10 seconds the Hub asks its MeshD to withdraw the node from the succession
(`POST /v1/withdraw`). Every member learns it from the next probe and the role
goes to the next candidate, which still needs its majority before it writes. The
withdrawal ends 5 minutes after the last sign of a stopped disk, so a series of
pauses moves the role once. Shorter pauses never move it. While any live member
runs a MeshD without this call, the role stays where it is.

A change of rights that takes longer than a second asks the majority again before
it counts. When the role moved meanwhile, the former coordinator puts its previous
authority back and answers with an error. Its late write therefore never competes
with a generation of its successor, and it catches up as an ordinary member.

The final live coordinator check and nginx route for the agreed writer are both required.
`tests/e2e/node/ordered_writer_restart.py`
measures three members through the production resolver: a Hub restarted within
a second, a stop held past the mirror's freshness, and an isolated mesh where
every member self-elects. Each must recover within 30 seconds and stay recovered.

Run `--scenario fleet` in a fresh network namespace with `socat` installed to
enroll both readers and route the loopback-only successor through a private
forwarder. The original writer stays down until public discovery of the
exposure list completes on the successor. The final check requires the priority
writer to return and both other members to become readers. The interval from
first failure to sustained recovery can include successful calls in between.

No shell mutation is retried by this path. A dropped reply after execution
is not evidence of non-execution. Retriable effects require durable deduplication
at the target with the same operation key across Hubs, recovery of pending
delivery, and bounded expiry of completed receipts. The direct failover test
stops the former process and proves the survivor can serve; the guarded public
path deliberately cannot infer that stop from a timeout. Automatic single-node
availability with partition-wide exclusion requires a separate durable fence
or exclusive lease. This check cannot fence other entry points, revoke already
dispatched work, or turn LWW into consensus. Recover uncertain edits by their
actor-bound receipt, never by nginx retry.

Before activation, reconcile managed and installed upstream inventories, save
the exact active configuration for rollback, and verify both identities, auth
generations, resource headroom and authenticated MCP admission directly. Test
the candidate with nginx config validation and isolated heartbeat, MCP, browser
and lost-agreement checks. Coordinate activation via the managed ingress
controller; retain the admission pause if rollback would select a reader.

## Record exchange

One exchange runs per peer, over MeshD when it is configured and over the private
HTTPS origins otherwise. A pair compares fingerprints of the shared records. When
both sides have read each other's current version, they stay silent and compare
again every 30 seconds. A local change starts an exchange at once; an unconfirmed
one is offered again after 2 seconds. Records travel in parts of at most 96 KiB,
because MeshD refuses a control reply over 128 KiB.

Executor enrollments stay shared: the next coordinator knows an executor's own
credential only from its record. Idempotency reservations do not leave their Hub.
A follower saves the executors it hears locally and never tries to order an
enrollment. MeshD's load tables have no reader here, so generated configs publish
them once an hour, and a config generated earlier is updated at the next start.

A member of an earlier release answers only full record lists. The pair then
exchanges those every 2 seconds, as before, until both are updated.

The Hub keeps the last observer view in memory. `status_file` still carries it to
other processes, but a blocked disk no longer makes this Hub refuse admission.

`sudo unshare -n python3 tests/e2e/node/ordered_sync_traffic.py NODE MESH_BIN_DIR`
counts the traffic of three idle members and times one change. Add
`--old-node NODE --old-member a` to check a domain with two releases.
`ordered_slow_commit.py` beside it, run the same way, slows one member's disk while
rights change and fails on any refusal at the public entry. With `--freeze 40` the
coordinator's disk stops instead, and it fails on any request that hangs.

## Development acceptance

Run `sudo unshare -n python3 tests/e2e/node/ordered_mesh.py /absolute/path/to/gptadmin-node /absolute/path/to/mesh-bin` on Linux with nginx, iproute2, util-linux, OpenSSL, mesh-node and mesh-roster available. The scenario uses private test credentials, a signed roster, a temporary bridge and a separate network namespace for each of two nodes. A TLS ingress must continue serving the same route through primary failure and return.

Add `--member-recovery` to exercise the packaged meshd and an owner-enrolled reader. Its native heartbeat must bootstrap the snapshot without an external synchronization script. The same caller executes a real command before the outage, on the alternate coordinator, and after the primary returns. The test requires reader authority to recover without a reader restart or a newer auth generation, then initializes MCP directly on that reader. Explicit pre-execution retryable rejections may be retried; accepted or unknown deliveries are never replayed. Public Product CI runs this gate against the exact Linux amd64 release package.

T13 covers migration of existing authority data, the full authorization and enrollment lifecycle under partitions, operational rollback, long-running retention and load, and the decision about retiring Raft.


## First-run observer provisioning

The node package may carry `mesh-node` and `mesh-roster` beside
`gptadmin-node`. When ordered mode starts without `ordered.json`, it creates
`ordered-mesh/node.key`, a domain signing key, a signed single-node roster,
the pinned `domain.key.pub`, `observer.json`, and `ordered.json`, then
supervises `mesh-node` until the Hub stops. `GPTADMIN_ORDERED_INVITATION`
points to an invitation produced by `mesh-roster publish` on an existing
domain. `GPTADMIN_ORDERED_PEERS_JSON` supplies the private Hub peer entries
needed for digest exchange. If the tools or invitation cannot be read, the
Hub continues with its local ordered store and serves requests.

### One observer per node

One iroh endpoint owns `node.key`. When `ordered.json` names a `mesh_socket`,
the Hub supervises `meshd` alone: the daemon runs the succession rounds and
serves its view over the socket, and the Hub republishes that view into
`status_file` for file consumers. Only a node without the daemon runs
`mesh-node`. Starting both with one key leaves them competing for the relay
binding, and one of the two views sees every peer dead.

A status file older than one minute is a leftover, not an observation: the
node no longer runs an observer, so the recorded coordinator does not fence
its writes. `/healthz` reports the inputs under `ordered`: `observer`,
`coordinator`, `roster_member`, `status_fresh` and `writable`. `node_id` and
`writer_id` are mesh NodeIds, so the coordinator's own id equals the writer id
every other node reports.

Every member must hold the same signed roster, and the roster must list each
node's mesh NodeId. Distribution is manual: publish on the domain key holder
and copy the signed file to each node's `roster_file`; a strictly greater
version replaces the cached one. A node missing from the roster never becomes
the coordinator and keeps refusing control writes.

### Replicated profiles and local instruction sets

The `policy` records reach every node, but each node provisions its own named
instruction sets. A profile bound to a set this node does not have stays
loaded with its restrictions; only its instruction context fails closed, and
`/healthz` names the profile under `access_profiles_dangling`. Provision the
missing set on that node to clear the entry.

## OAuth consent through the reader

`oauth_writer_return.py NODE MESH_BIN_DIR --third-writer` uses one browser consent,
then rotates on A, C, B and A again through the same TLS address. With A offline,
the fixture signs a new priority order to keep C available as B's witness. The
first handoff waits for the actual grant on both readers, not just a generation
counter. On C the test drops B's first positive acknowledgement after persistence.
The writer retries the same receipt and transport ID once on a transport error,
within the original deadline. A negative vote is final. The return does not wait
for a test-side snapshot copy.

For a multi-member MeshD roster the coordinator asks peers to persist an
authenticated successor digest before returning a refresh response. The proof
binds the public origin and resource. The receipt contains neither bearer nor
profile. A returning writer can follow the chain only from an existing active
grant, inheriting its local scope and connection. This does not bootstrap a
missing registration. During mixed-version updates a lack of compatible
witnesses returns `temporarily_unavailable`.

The public Node artifact gate runs `ordered_mesh.py --member-recovery --ws-recovery --client-access`.
The browser enters through TLS and reader-side nginx. The consent request, code exchange,
refresh and effective access probes must reach the agreed writer. A missing registration
is an error even when the callback is globally allowed. The writer imports the old root
registration file only at generation zero; later restarts load the active snapshot.
The owner can restore an absent record with a same-origin authenticated POST to
`/admin/api/oauth/recover-registration` containing `client_id` and `redirect_uri`.
The original local registration must exist, be active and contain the exact callback.
Recovery never chooses a grant. Start authorization again after recovery.

The first refresh record ID is the signed `connection_id` across rotations. The separate
`oauth_binding_id` selects an explicit permission row in the admin inventory. Old grants
keep their original registration policy and cannot be selected for replacement by alias,
callback or issue time. A bearer without verified lineage must refresh or reauthorize
before keyed executor retries. A new authorization does not revoke old siblings.
