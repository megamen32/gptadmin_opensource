# Unchanged 1238 → cooperative transition: stop before handoff

**Isolated observation, 2026-12-13.** This is a negative compatibility
result, not proof of upgrade or rollback. The fixture starts the unchanged
1238 writer, an enrolled 1243 reader, signed two-node mesh, TLS nginx and the
private admission gates used by #270. It does not change installed services.
The 1238 binary SHA-256 is
`680d6307971eed7943a4a3902cea3207d6443c75f4776411996da5b5ab3d23ac`.
The 1243 reader is the `bin/gptadmin-node` in the verified 1243 archive
(`0a38471d5b17c721660ebe0aa196a6d1bf3cca9c42f789c887d4abb75b63d11a`);
its binary SHA-256 is
`21171d51509e4fd5e283917c3a382df5c447957eff180d6b5d3c2e4aa71b3352`.
Both process executable paths were checked against these fixture binaries.

## First unsupported step

The actual 1238 handoff **preflight** returned HTTP 200: inherited socket,
idle, not ready. This is not a transition receipt and is not a failure of
socket activation. A separate local lock probe confirmed the unchanged
writer still exclusively owns its auth runtime. Its ordered image had no
staged epoch. A real #266 staged committer refused a write without an epoch.

The 1238 source checks `writable()` before `ApplyBatch`; the latter holds
only its process-local mutex when it installs an LWW image. The unchanged
writer does not compare the #266 epoch while committing. A candidate-only
fence therefore cannot revoke that writer. The test stops **before** sending
handoff begin: a ready lease alone would not satisfy the commit fence
prerequisite. It does not install a test epoch and does not infer a future
stale-write refusal from the separate missing-epoch control. A cooperative
upgrade of the old writer or an independently enforced commit boundary is
still needed; no narrow candidate-only production fix establishes that.

## Baseline client results

The final run used authenticated native MCP calls throughout the preflight.
Every acknowledged writer-targeted nonce matched the durable effect ledger;
no denied operation had an effect and nothing was resubmitted.

| Route | Receipt reads | Writes | Effects |
| --- | --- | --- | ---: |
| Shared TLS ingress | 8 successful | 3 successful | 3 |
| Fixed writer TLS | 8 successful | 4 successful | 4 |
| Staged TLS → reader nginx | 10 HTTP 503 | 10 HTTP 503 | 0 |
| Direct reader TLS | 13 RPC `-32002` | 5 application denials | 0 |

Slowest sampled call: **1,272 ms**. These route denials are existing baseline
behavior, not a continuity success; prior [mixed-version routing](native-routing-staging-20261213.md)
also observed 503. A persistent authenticated connection to the fixed writer
returned the same original receipt before and after the preflight on the same
socket. A writer-owned accepted task produced one nonce, waited while traffic
and preflight ran, then completed once; its original receipt and the retained
reader-owned receipt were read. Both Nodes remained alive, the original signed
coordinator remained selected and the reader stayed read-only.

The owner cannot be transferred safely at this first unmet prerequisite, so
**no replacement or rollback was attempted in this run**. Prior #263 crash
tests observed failed writes and an unavailable writer-owned task lookup;
they do not prove planned-transition rollback or an eventual task result.
#270 proves a different case: two cooperative builds, quiescent task completion
and admission gates, not this 1238 transition. We did not test established
connections across a replacement, abrupt crash recovery, unrestricted client
deadlines or sole authority throughout an actual legacy cutover.

## Reproduce

With a private `$D`, a `tmp/` directory, the exact 1238 `writer-1238`, the
verified 1243 archive extracted into `$D/`, and the #266 tagged
`bin/writer-1` from the 1238-compatible fixture:

```sh
PYTHONPATH=scripts:tests/e2e/node python3 -B tests/e2e/node/legacy_transition.py
go build -o "$D/bin/ingress" tests/e2e/node/ingress.go
sudo -n env TMPDIR="$D/tmp" unshare -n python3 -B tests/e2e/node/ordered_mesh.py \
  "$D/bin/gptadmin-node" "$D/bin" --member-recovery --ws-recovery \
  --upgrade-from "$D/writer-1238" --legacy-transition
```

The gate decision and ledger reconciliation have direct black-box tests;
the actual mutation, ownership and client results come from real processes.
