# Member outage: a new owner approves the executor explicitly

**Isolated acceptance, 2026-12-14.** This note records the repair of the
public `member-outage` job that failed in
[megamen32/gptadmin_opensource run 49177949206](https://github.com/megamen32/gptadmin_opensource/actions/runs/49177949206)
(`before outage node100: accepted task did not finish`,
`member_outage_run.py:257/397`). It also covers the three quorum jobs of the
same run that shared the symptom. Nothing here changes an installed service,
a real grant or the public mirror. Every run used a loopback-only container
(`--network none`), synthetic identities and temporary state.

The owner decision that bounds this work: when a previously standalone Node
joins a new owner, its physical executor **keeps its identity but not the
owner's trust**. The new owner must approve that exact identity explicitly.
Trust is never transferred automatically.

## Root causes

| Job | Observed | Cause | Change |
| --- | --- | --- | --- |
| `quorum-outages` | After the leader crashes, a task for the survivor's embedded executor stays queued. The capability probe gets `403`. | The new leader routed its own embedded executor's probe to the endpoint meant for ordinary members, which rejects a voter. | `2f25674b` routes the probe through the local executor path. |
| `quorum-fencing` | `read_at` times out awaiting `shell:node1` during a partition. | Same probe-routing defect. | `2f25674b`. |
| `quorum-dispatch-capacity` | `task_outcome_unknown` through `fresh_client`. | A full dispatch journal was reported as an unknown outcome instead of a confirmed refusal before execution. | `2f25674b` reports the capacity refusal as final. |
| `member-outage` | `before outage node100: accepted task did not finish`; a member's executor was refused `503` on the queue. | An ordinary standalone owner wrongly refused queue service to enrolled member executors. | `de4143e6` lets a standalone owner serve authenticated member executors; an ordered follower still may not. |

The Linux package path (`reader-upgrade-before`, the 1228 writer refusing the
member durable-capability probe with `403`) is a separate candidate,
`9be6182a`, owned by the Linux package owner. It is merged into this branch
for combined verification and does not overlap the changes above.

## The approval gate is an existing contract

The first fixture draft asserted that a task submitted to an unapproved
executor must be *refused*. That assertion was wrong, and the draft was
removed. Since `021cf5a4` the Hub `awaiting_approval` state and
`approve_pending_server` **gate queue delivery**: work submitted before
approval is held, the executor's poll receives `awaiting_approval` and no job,
and the held work is delivered once the owner approves.
`TestUnknownShellIdentityAwaitsApprovalBeforeQueueDelivery` fixes that
behaviour. The fixture now proves the trust boundary the owner asked for,
without changing this contract:

1. After `node100` and `node88` join the new owner, each executor is listed
   `awaiting_approval` with `approved: false`.
2. Its listed `server_id` and `fingerprint` equal the identity file on that
   node's disk: the pending row is this exact physical executor.
3. Work submitted now is held. After three seconds the command's marker file
   does not exist on the node and the task is not `completed`.
4. The isolated owner approves that exact executor through the supported
   public path (`approve_pending_server`).
5. The caller cancels its own held task through the writer. The task reads
   `cancelled`. A refused reply is also accepted; in that branch nothing is
   held.
6. The isolated owner approves that exact executor through the supported
   public path (`approve_pending_server`). Neither the cancelled nor the
   refused command runs afterwards.

A trial that refused held work at submission made a real external check pass
but broke the documented contract test; it was discarded rather than kept
behind the passing check.

## Commands and results

Build the two images from the candidate tree, then run each scenario in its
own container:

```sh
docker build -q -f tests/e2e/failover/Dockerfile -t local/quorum-outage-owner:tree .
docker build -q -f tests/e2e/node/Dockerfile.quorum \
  --build-context failover_runner=docker-image://local/quorum-outage-owner:tree \
  -t local/quorum-matrix:tree .
```

Member outage (the public job's own command):

```sh
docker run --rm --init --network none \
  --tmpfs /tmp:rw,nosuid,nodev,exec,size=512m \
  local/quorum-outage-owner:tree \
  python3 /src/tests/e2e/node/member_outage_run.py /usr/local/bin/gptadmin-node \
  --shell-binary /usr/local/bin/gptadmin-shellmcp
```

Quorum cases (`make test-quorum-failover` runs `fencing` the same way):

```sh
docker run --rm --init --network none --cap-add NET_ADMIN \
  --add-host node0.test:127.0.0.1 --add-host node1.test:127.0.0.1 --add-host node2.test:127.0.0.1 \
  local/quorum-matrix:tree \
  python3 -B /src/tests/e2e/node/quorum_failover_run.py /usr/local/bin/gptadmin-node /tmp \
  --shell-binary /usr/local/bin/gptadmin-shellmcp --case <outages|fencing|dispatch-capacity>
```

| Scenario | RED, exact public base `65da99b7` | GREEN, candidate |
| --- | --- | --- |
| `member-outage` | `timed out waiting for node100 pending approval`: the executor never reached `awaiting_approval` at the new owner. | passed, exit 0 |
| `quorum --case outages` | Task for the survivor's embedded executor stays queued; probe `403`. | passed, exit 0 |
| `quorum --case fencing` | `read_at` timeout awaiting `shell:node1`. | passed, exit 0 |
| `quorum --case dispatch-capacity` | `task_outcome_unknown`. | passed, exit 0 |

From `go-hub`, the focused regression set passed on the candidate tree:

```sh
go test ./internal/hub -run 'Test.*(Queue|SelfEnroll|Executor|Quorum|Approval|Peer|Node)' -count=1
```

## A held task can be cancelled through the writer

**RED → GREEN, same fixture.** While the task was held, `mcp.tasks.cancel`
for it answered `task_unavailable: task is absent or inaccessible to this
caller`, although `mcp.tasks.get` returned the same task. Node logs showed
why: the record of a task for a member executor is held on that member
(`node100`). Reads already follow the owner handle to it; `cancel` only
checked the writer's own job tables (`mcpTaskGetForRequest`).

The fixture now cancels the held task before approval, requires the task to
read `cancelled`, and requires the command never to run after approval.

| Tree | Result |
| --- | --- |
| `92d7af78` plus the new fixture, Code Mode hookup removed | RED at `member_outage_run.py` cancel: `MCP task call failed (task_unavailable, HTTP None)`, exit 1 |
| candidate with `taskControlAtOwner` | GREEN: both members cancel, held commands never run, full outage scenario exit 0 |

`taskControlAtOwner` in `task_control_owner.go` keeps the local path first.
Only when the record is not held here does it resolve the owner through the
same `lookupOwner` that `get` uses, which authorizes the caller at the owner,
and forwards `tasks/cancel` to that peer with the caller's own bearer. The
owner re-authorizes; nothing is granted by forwarding. No reachable owner is a
failure, never a success.

The initial change did not cover root MCP `tasks/cancel`; its subsequent
direct-protocol regression and fix are documented below.
`TestTaskControlAtOwnerFailsClosedWithoutOwner` is a guard written after the
initial change; its own RED is the fixture run above.

The fixture's first draft expected the cancelled task object as the reply.
The protocol reply is `{"resultType": "complete"}`; the fixture now reads the
task again and checks its status.

## Direct MCP cancellation

The same isolated member scenario was run against `7a0791d4` with an
additional required task ID and a direct JSON-RPC `tasks/cancel` call through
the writer. Before the direct-MCP fix, the foreign synthetic caller was denied
and the authorized task owner received `unknown taskId` (RED). With the fix,
both member executors returned task IDs, denied the foreign caller without
changing the task, accepted the owner's cancellation, reported `cancelled`,
and did not execute the command after explicit approval (GREEN). The retained
`member_outage_run.py` exercises direct MCP and Code Mode cancellations, and
the complete member-outage scenario passed; focused Go task-control tests
also passed. These runs used synthetic credentials in an isolated container.
