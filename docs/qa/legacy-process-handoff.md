# Same-host 1238 → 1243 → 1238 lifecycle rehearsal

**Isolated, 2026-12-13.** This is a same-state, same-host planned stop/start,
not the distributed commit fence in #266. The writer binary changes from
unmodified 1238 to packaged 1243 and back; a separate enrolled 1243 reader
remains present. The signed coordinator and auth source remain the original
writer and the reader remains read-only. No production service, SSH or
private CI was used.

## Measured result

In the final successful run, the shared and fixed writer routes returned
**91/91** successful authenticated requests: 67 reads and 24 writes. Those
writes produced exactly 24 effects. The staged reader ingress returned 90
HTTP 503s, then 22 successful reads and 10 successful writes; the direct
reader returned 167 RPC errors and 103 write denials. All 34 acknowledged
writes across routes matched the ledger exactly. No client replay occurred.
Maximum measured request latency was **10,852 ms**.

| Transition | Gate closure to reopening | Drain until ready | Process gap |
| --- | ---: | ---: | ---: |
| 1238 → 1243 | 5,849 ms | 5,214 ms | 202 ms |
| 1243 → 1238 | 9,449 ms | 8,826 ms | 202 ms |

The fixture explicitly set `MCP_RELAY_POLL_MAX_TIMEOUT=5` on both isolated
nodes; this is **not** evidence for the default long-poll setting. In both
directions, actual `ready_to_stop` was true with all four counters zero, and
the fixture found no JSON receipt in its isolated outbox or dead outbox. The
writer-owned accepted gated task finished once before the outgoing process
stopped. Its original receipt, an earlier writer receipt and a reader-owned
receipt were read from both successor and rollback. The two processes exited
with status zero before launch; the local auth runtime lock was held by the
supervisor during the gap. A separately launched 1238 process was refused
both while the supervisor held the lock and while the successor held it.
This establishes local exclusion for the exercised shared state, not an
independent or distributed fence.

Each loop issued its next request after the previous reply; the test did not
force a new request to arrive during the process gap or prove that every
stream had an outstanding request across both gaps. The admission gates and
the observed successful calls do not by themselves prove either condition.

## Important negative run

Without the five-second isolated override, the first writer still had an
active callback after 15 seconds, although its six recorded shell tasks were
complete and the fixture outbox was empty. With a 70-second limit it reached
zero and both processes changed, but the original task lookup after rollback
returned RPC `-32002` at that observation. Eight shared reads, eight shared
writes, eight fixed reads and eight fixed writes timed out; staged also had
timeouts. All observed nonce ledgers reconciled. The lookup was not retried,
so this does not establish permanent loss. Never claim default-setting
continuity or rollback receipt recovery from the successful tuned run.

`ready_to_stop` is not proof that all durable receipts have been delivered:
the existing counter excludes aged or repeatedly failed outbox entries. The
fixture checks its outbox files separately, but does not prove arbitrary task
stores or orphaned processes. The supervisor releases its lock just before
launching the next process; an uncontrolled local restart could win that race.
The test never opens ingress before verifying the new process and lock, but it
does not prove an external supervisor cannot admit a different claimant. The
existing runtime lock covers only cooperating processes sharing that state.
No epoch was imposed on unchanged 1238, no distributed exclusivity or
restart after supervisor crash is proven, and the task did not run across
process death. Direct-reader and staged-ingress denials remain explicit, so
this is not uninterrupted service across every route.

## Reproduce

Use the private fixture and exact binaries described in
[legacy transition boundary](legacy-transition-boundary.md), then:

```sh
PYTHONPATH=scripts:tests/e2e/node python3 -B tests/e2e/node/planned_legacy_handoff.py
sudo -n env GPTADMIN_QA_POLL_MAX=5 TMPDIR="$D/tmp" unshare -n python3 -B \
  tests/e2e/node/ordered_mesh.py "$D/bin/gptadmin-node" "$D/bin" \
  --member-recovery --ws-recovery --upgrade-from "$D/writer-1238" --legacy-lifecycle
```

Omit `GPTADMIN_QA_POLL_MAX` to exercise the unchanged default; the observed
default result above is negative. The explicit fail-closed and all-zero
counter decisions have black-box contract tests.
