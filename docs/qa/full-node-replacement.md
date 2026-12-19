# Full Node replacement and rollback — isolated, 2026-12-13

Extends [ADR 0002](../adr/0002-staged-ordered-commit.md) and #266. Two
`stagedcommit` builds of the **same source** have different build labels.
The whole Hub + embedded executor process changes A → B → A. Each successor
must have a new PID, the expected executable, the inherited listener, local
executor online and exclusive auth-state ownership. The original signed mesh
coordinator stays selected. Both auth snapshots must name the same original
writer; the enrolled reader must remain read-only. The supervisor acquires
the released runtime lock, advances the worker epoch and verifies refusal of
a stale write with the correct base digest and unchanged on-disk image.

## Measured result

Final rehearsal: **149/149** traffic calls returned exact results. No denials,
transport failures, duplicate effects or client retries. The slowest response
took **9,546 ms**. Counts exclude separate setup and retained-task checks.

| Route | Original receipt reads | Writes | Nonce effects |
| --- | ---: | ---: | ---: |
| Shared TLS | 27 | 12 | 12 |
| Fixed writer TLS | 28 | 12 | 12 |
| Staged TLS → reader nginx | 48 | 22 | 22 |
| Total | 103 | 46 | 46 |

| Transition | Close request to reopen request | Exit to launch | Calls spanning gap | Fresh calls during gap | Slowest fresh call |
| --- | ---: | ---: | ---: | ---: | ---: |
| A → B | 4,005 ms | 256 ms | 12 | 6 | 3,607 ms |
| B → A | 6,021 ms | 245 ms | 12 | 6 | 4,020 ms |

Times are monotonic supervisor observations; exit-to-launch excludes successor
startup. Both stale commits were rejected without changing the image. All
three writer task receipts and the pre-existing reader receipt were recovered
on rollback. Build SHA-256 values:

* A: `3aa1ef55afb11466883adc0cf848365a95e49a9c424dea705ec601e4902f65e7`
* B: `4c9a9621460f4118327caa02a458eb0da81168baa5ddf98691dbb45e23348919`

## What the clients see

Six independent loops submit authenticated native MCP `tasks/get` and
`tools/call` over the shared TLS endpoint, fixed writer TLS endpoint and TLS
front of the reader-side nginx route. Each waits 100 ms between responses
and the next call. The original bearer is reused. Each write has a new nonce
and idempotency key. A reply must contain exact stdout and exit code zero;
readback must include the original task ID and successful output. Each
route's ledger must equal the multiset of acknowledged effects with no
duplicates. A denial, timeout, late result (>12 s) or missing sample fails.

The QA proxies stop admitting work and finish active HTTP requests before
Node handoff. A writer-owned task has already written a nonce and is waiting
for release. After the Node pauses its listener, release it and wait for its
terminal reservation before sending SIGTERM. Verify its original ID, key,
witness, terminal expiry, stdout and single invocation after replacement.
Repeat on rollback and recheck earlier receipts, including the reader's.

Each proxy counts MCP POSTs blocked at its gate. Six calls must be waiting
before stopping the writer. After exit, submit six additional independent
calls and require twelve waiting **before** launching the successor. Each
stream must produce a successful response for both cohorts after reopening.
There is no client resubmission. Execution pauses and callers wait; the test
does not claim uninterrupted execution, bounded latency outside this sample,
direct-reader dispatch, persistent client connections, a long-lived command
migrating between processes or abrupt Node death recovery.

## Negative controls and prerequisites

* Without socket activation, the handoff endpoint returned 412. With only
  socket activation an attempted stop exited nonzero and a fixed write got
  502. Timeouts while that failed rehearsal unwound are not a successful
  replacement sample.
* Gating only **after** reader-side nginx resolution failed: a new read and
  write got 503 with the peer absent. The staged TLS front now waits **before**
  nginx asks the reader to resolve authority. It uses the original resolution
  check when reopened; no cached grant or forced promotion.
* Unchanged 1238 can bypass the commit protocol. Its [actual crash control](native-routing-staging-20261213.md)
  remains negative. This requires cooperative binaries, retirement of unfenced
  writers, local durable state, a stable admission proxy for every tested
  path, and a task that can finish before stop. No deployment inference.

## Reproduce

Use the Linux prerequisites and worker builds in ADR 0002 (`$D` absolute,
private, with `tmp/`, `bin/`, mesh tools and both committer slots). From the
checkout root:

```sh
set -e
PYTHONPATH=scripts python3 -B tests/e2e/node/ordered_node_replacement.py
go build -o "$D/bin/ingress" tests/e2e/node/ingress.go
for slot in A B; do
  go -C go-hub build -tags stagedcommit \
    -ldflags "-X github.com/megamen32/gptadmin/go-hub/internal/hub.BuildVersion=stage-$slot" \
    -o "$D/node-$slot" ./cmd/gptadmin-node
done
sudo -n env TMPDIR="$D/tmp" unshare -n python3 -B tests/e2e/node/ordered_mesh.py \
  "$D/node-B" "$D/bin" --member-recovery --ws-recovery \
  --upgrade-from "$D/node-A" --node-replacement
```

### Optional preparation boundary (1.2.5.1)

The experimental Node startup gate is opt-in via `GPTADMIN_NODE_STANDBY=1`.
It requires a loopback listener and existing private parent stdin/stdout pipes;
it is incompatible with provisional Reader onboarding. A single JSON
`prepared` message returns PID and listener address only. The process does not
open the production state or serve the listener before the controller sends
`ACTIVATE\n`. The wait is limited to 30 seconds; EOF, malformed input or
cancellation exits without activating. On activation the same process enters
the unchanged Node runtime: the real state lock and ordinary admission checks
still apply. `prepared` does **not** mean the candidate owns authority or that
the public ingress may cut over.

Run `python3 -B tests/e2e/node/planned_replacement_startup.py CANDIDATE [PREVIOUS]`
to check the process boundary. With a previous Node binary, the test also
proves an old runtime keeps its real state lock and serves MCP during the
candidate's preparation; after old exit, the same candidate PID takes that
lock and serves MCP alone. This is a local process test, not a proof of live
task continuity, routing through a public ingress, or stopping the old
process after that path has cut over. No updater calls this gate yet.

### Local controller and actual MCP route rehearsal

The controller in `scripts/gptadmin_planned_handoff.py` runs one prepared
process and requires a confirmed ingress hold before retiring the old runtime.
It leaves the state and authority checks in the normal Node startup. It does
not release the gate until the new process owns the runtime lock and passes
authenticated MCP; after release, it requires MCP again via the unchanged
ingress address. If that path fails, it re-establishes the hold before stopping
the candidate. An unconfirmed hold forbids further changes. Recovery opens
the gate only after the old route is proven, and is never reported as a
successful update.

Use `python3 -B tests/e2e/node/planned_replacement_controller.py PREVIOUS CANDIDATE REVISION`
with the unpacked previous 1250 package binary and the 1251 candidate.
REVISION is the full Git SHA embedded in CANDIDATE. The Linux fixture always
runs both socket-activated compatibility and process-owned modes. For the
former it asserts the previous PID adopted its parent's exact listening
socket inode. For the latter the previous Node binds its own loopback port;
it has no activation environment or inherited listener, and the fixture
asserts that the actual PID owns the listening kernel socket. This mode
does not call the socket-activation-only handoff endpoint.

The fixture runs nginx and the real Bridge on disposable loopback listeners.
It starts a task once, fills the three test queue slots with independent MCP
first reads, and requires their original completed receipts with only the
responder version changed. An overflow MCP request is refused before dispatch
while all three slots remain held. An incompatible candidate can be checked
with `--expect-refusal`; the active path and effect must remain unchanged.
An exact installed 1249 binary can be exercised as an independent control
with `--previous-version 1249`; the default expected previous version is 1250.

This is not a production updater entry point. Production still requires
durably supervised slots, an independently managed ingress route and a
supported transfer seam on the actual installed authority mode. This
rehearsal stops the old process while the queue is held, before lock transfer;
it does not assert that the old process can keep proxying after the new
instance activates.
