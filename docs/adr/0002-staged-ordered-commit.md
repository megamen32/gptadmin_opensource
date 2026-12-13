# 0002 — Transfer the ordered commit role below a stable Node

**Decision: isolated experiment only, 2026-12-13.** ADR 0001 still governs
coordinator selection. No reader promotion, heartbeat-based takeover or change
to the installer. [The crash control](../qa/native-routing-staging-20261213.md)
shows why killing the owner is not a transition protocol.

Keep one Node, its auth runtime lock, task SQLite, executor and client ingress
alive. Move only publication of its `ordered-control.json` to cooperating,
one-shot Go workers. This puts the fence below `ApplyBatch`, `UpdateOperation`,
seed and merge. The Node alone computes images, serially under its store mutex.
The workers are two builds of the same protocol with different slot identities.
They are not two full Nodes or two replicas.

* Bootstrap generation 1 only in a fresh private fixture. A separate controller
  compares the expected generation and advances by one. Odd generations select
  the initial binary, even generations the candidate. Rollback advances again;
  an old process cannot regain authority when its binary returns.
* Both slots and the controller lock the same stable local file. Inside the
  lock a worker must match its immutable generation and the SHA-256 of the
  previous image. Transfer and commit each sync a temporary file, rename and
  sync the parent before releasing the lock. Never lock the replaced inode.
  Missing or malformed authority is an error. This requires a trusted local
  filesystem and cooperative processes; it is not distributed consensus.
* After a lost worker reply the Node checks the exact proposed bytes under
  the lock and syncs the directory again. If the generation changed and the
  original base still matches, the new worker may publish that same proposal
  once. Otherwise a mismatch fails closed. Never issue another MCP command.
  The original task ID and receipt remain with the live Node.

Unmodified 1238 can write directly and cannot be either participant. First
quiesce and retire unfenced writers or enforce access outside them. A candidate
alone cannot fence them. This decision does not protect a killed Node's local
tasks, transfer auth or task databases, or guarantee availability on every
route. The per-image subprocess and full-image comparison are staging costs,
not a release design. Do not mix tagged and ordinary binaries on one state.

## Reproduce in a disposable Linux network namespace

From the repository root, use a private scratch directory `$D` with `tmp/`
and `bin/` containing the fixture's `mesh-roster`, `meshd` and `mesh-node`.
The harness requires nginx, OpenSSL, iproute2 and network namespace privileges.

```sh
set -e
go -C go-hub test -tags stagedcommit ./internal/hub/quorum -run 'Ordered|StagedCommit'
go -C go-hub build -tags stagedcommit -o "$D/node" ./cmd/gptadmin-node
for slot in 0 1 controller; do
  go -C go-hub build -tags stagedcommit -ldflags "-X main.slot=$slot" \
    -o "$D/bin/writer-$slot" ./cmd/staged-writer
done
sudo -n env TMPDIR="$D/tmp" unshare -n python3 -B tests/e2e/node/ordered_mesh.py \
  "$D/node" "$D/bin" --member-recovery --ws-recovery --commit-handoff
```

The barrier stops a real commit process before it takes the lock, changes the
generation and resumes it. The next worker is killed after publication but
before it can exit successfully. The fixture requires a stale refusal and
exact readback after SIGKILL in **each** direction. A passing fence test
is not an all-route continuity gate. The negative `--writer-crash` scenario
still uses unchanged binaries and a separate fixture.

## Observed 2026-12-13

With generations 1 → 2 → 3 both interrupted native writes returned exact
stdout. The shared, fixed writer and staged nginx paths succeeded at every
sample. The direct reader denied dispatch to `shell:a` before transfer, on
the candidate and after rollback (no active queue poller). In total 14 calls
matched 11 ordered nonce effects, with zero effects for those three denials.
Separately, 26 authenticated `tasks/get` reads succeeded while the test ran.
The gated writer task executed once; its original ID, reservation key and
witness survived, with terminal expiry and exact successful output on the
candidate and after rollback. An earlier reader task remained readable.
This is evidence for lost **committer** acknowledgements, not recovery of a
task after the **Node** itself dies as in #263.

## Follow-up: planned replacement of the full process

The [full Node rehearsal](../qa/full-node-replacement.md) adds an external
admission barrier **before** writer resolution, inherited TCP listener and
graceful task completion. The retiring Node records a terminal outcome before
exit. Only after exit and exclusive lock acquisition may the supervisor advance
the generation, then start the successor on the same state. Rollback uses the
same protocol. This makes queued client calls measurable across the gap; it
does not make the writer available for execution during that gap. The fixture
is not an installed updater and cannot be used to promote a reader.
