# Production authority: Order It ID

**Status:** Accepted

## Decision

GPTAdmin node-100 production authority is Order It ID (ordered mesh), not Raft. Reject the paused Raft transient-auth experiment as the production authority path. Do not merge or deploy that experiment, switch production authority mode, or route around the ordered path to certify recovery.

## Evidence criteria

Establish active authority from the live `/healthz` `mesh_mode` and `ordered` fields, the supervised `meshd` process, and the affected real consumer flow. `/version` capability flags and `quorum` package names do not establish active authority. A healthy ordered reader alone does not prove public failover or restoration: verify the authenticated consumer through the alternate node and the restored writer separately using the guarded operational procedure.

## Consequences

- Preserve the existing authorization and ordered authority path during updates, failover, and recovery; do not substitute Raft to make a check pass.
- Ordered operation has partition and availability tradeoffs; consult [Ordered mesh](../ORDERED_MESH.md) for its actual behavior and limitations. This decision does not claim quorum consistency or successful failover without evidence.
- Raft code and retained data are not removed by this decision; any future authority change requires a separate decision and migration plan.
