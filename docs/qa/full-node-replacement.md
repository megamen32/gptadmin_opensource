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
