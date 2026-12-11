# Ordered mesh (T11)

`GPTADMIN_MESH_MODE=ordered` is now the default for new installs and upgrades. Set `GPTADMIN_MESH_MODE=raft` to keep the existing Raft path. Ordered startup skips the Raft listener, log, bootstrap and majority admission. Each Hub persists its replica in `GPTADMIN_CONFIG_DIR/ordered-control.json`.

Run mesh-core's `mesh-node` with a domain public key and signed roster listing the nodes as candidates. Use the ordered coordinator role and the mesh defaults (2-second probes, 3 consecutive misses, 10-second return delay). Supply its local atomic status file to GPTAdmin. The observer's coordinator serves control writes. If the file is unavailable or has no coordinator, the local write check allows the write. An observed failure can leave each partition with its own writer.

Set `GPTADMIN_ORDERED_CONFIG_FILE` or supply `ordered.json` under the config directory. The file contains the local mesh public NodeId in `node_id`, the mesh observer path in `status_file`, the existing private HTTPS identity paths (`tls_cert_file`, `tls_key_file`, `tls_ca_file`), and a `peers` array. Each peer supplies its mesh NodeId in `id`, TLS name in `server_name` and private HTTPS origin in `internal_hub_url`. Include the local node. Each side periodically sends its key/version digest to reachable enrolled peers and receives values it lacks. Records compare by HLC physical time, logical counter, then origin NodeId. Deletes retain a tombstone. Request reservations carry a TTL and partitions may accept duplicate requests. A fresh standalone install may omit this file and starts with a local ordered store. The optional `GPTADMIN_MESH_CORE_SOCKET` service remains disabled when unset.

## First-start migration

On the first ordered start, GPTAdmin imports missing keys from the node's local projections of the old control state. The sequence is enrollment registry, access profiles, membership nodes and grants, `exposures.json` grants plus HMAC/base-domain metadata, and the persisted idempotency reservations with their remaining TTL. Each import receives a fresh HLC record only when that namespace/key is absent, so restarting the process or rerunning the upgrade is safe. A node without a readable local projection starts with an empty replica and learns records through the existing ordered peer digest exchange. The old Raft files are retained for rollback and are not opened by an ordered node.

| Record | Current Raft behavior | Ordered mode |
| --- | --- | --- |
| Executor enrollment | The owner-local baseline includes registry enrollment identity, approval and credential digests. | LWW enrollment per executor. |
| Access policy | The auth bundle carries profiles along with managed token and OAuth client state. | Access profiles replicate per profile ID. |
| Service routes | Exposure grants, base domain and signing material use the exposure authority image with local-file fallback. The owner-local authority allowlist omits this domain. | One record per exposure plus shared exposure settings. |
| Authority | Raft persists election term and voter configuration. The Hub also projects the writer and membership epoch. | mesh-node publishes the local coordinator view. |
| Request keys | Owner-local Raft tracks scoped key, fingerprint, witness, owner, job handle and terminal expiry. | Local reservations use the existing operation transitions with TTL and LWW reconciliation. |
| Membership | The Hub separately persists the membership writer image with join grants and node enrollments. | GPTAdmin member and join-grant records replicate by key. The signed roster determines the coordinator candidates. |

Owner-local Raft also carries instruction sets, security settings, WebAuthn credentials, virtual MCP configuration and its baseline checkpoint. The older replicated storage mode additionally replicates task rows, controls, requests, webhook routes and receipts, and secret ingress state. These existing Raft storage modes remain available.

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
