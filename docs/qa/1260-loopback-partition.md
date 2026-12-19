# 1.2.6.0 loopback partition acceptance

Test: `GOMAXPROCS=2 go -C go-shellmcp test -p=2 ./internal/server -run '^TestSignedAuthorityAndJournalAcrossTwoRelayPartition$' -count=1 -v`.

Two disposable HTTP relays listen on loopback. A deterministic cut separates
five synthetic participants from two, then heals without changing OS routing.
This drives the real opt-in signed executor admission store and operation
journal, including reopening both after the first real append to a temporary
file. Only the approved owner advances the fence. The first request returns
503 *after* the append and receipt, deliberately hiding the outcome from its
caller.

The unchanged key recovers the retained receipt through the second relay with
exactly one total append. The control deliberately loses the logical key and
records two appends, demonstrating that this fixture detects a duplicate.
The old coordinator is refused on the five-node side, cross-cut requests are
unavailable, and after the heal the persisted newer revocation rejects both a
reintroduced old policy and a fresh policy from an unrelated signer. A denied
request does not invoke the native operation callback.

Scope: this is a Linux-oriented synthetic routing test of two existing local
boundaries, not seven native Raft voters, Iroh end-to-end relay acceptance, a
claim that the two-node side can elect, or production topology/throughput
evidence. The test composes the prior authorizer callback with signed admission
inside the fixture; it does not switch on a production integration. Native
router/Pi, multi-host failover during real transport loss, startup integration
and mixed-version resource/token benchmarks remain open.


## Seven authenticated Raft voters over loopback

`TestSecureSevenVotersFivePlusTwoLoopback` runs seven real Raft voters
through the existing authenticated TLS stream, with disposable keys and
in-memory storage. The test-local transport gate cuts existing cross-group
connections and prevents new cross-group dials; it makes no host network
changes. After a 5+2 split, the majority elects a leader, commits and reads
the next revision. The minority contains the old leader and cannot commit
or serve a linearizable read. Healing converges all seven at the majority
revision without the rejected write. This ran twice in isolation and once
more on the reviewed release worktree.

This is separate from the synthetic two-relay executor test above. It does
not establish HTTP admission, disk restoration, authenticated native queue
witnesses, OpenWrt/Pi performance, or physical fleet behavior.

## Matched Linux release baseline

The launcher in `tests/e2e/node/loopback_release_baseline.py` starts each
Node as a disposable Linux x86_64 process with its own empty state, fixture
credentials, two Go workers, and an inherited localhost-only listener. Before
counting operations it checks the version and full commit returned by the
live executable. Use the checksum verified, published 1.2.5.1 Linux Node
archive for the first binary and one locally built, source-identified
candidate for the second binary.

```sh
python3 -B tests/e2e/node/loopback_release_baseline.py \
  --binary /path/to/official-1251/gptadmin-node 1251 f489f75df67ab80c908f25a814288407271e474b \
  --binary /path/to/candidate/gptadmin-node 1260 "$CANDIDATE_SHA" \
  --rounds 4 --samples 250
```

Each round reverses or reuses the A/B order in alternation. After 24
warm-ups, the harness measures successful authenticated MCP `initialize`
round trips on fresh TCP connections, including response read time. It
counts HTTP headers, body and any chunk framing; TCP, TLS and relay framing
are not in this number. It records Linux process RSS, peak RSS and PSS
when available. Host load, CPU scheduling and allocator variance mean that
small samples or a single round are not a performance regression verdict.

This is a common-path loopback baseline, not a benchmark of actual command
execution, MeshD relay traffic, stable ID or epoch overhead, tokens,
OpenWrt/Pi, or the real fleet. The two topology fixtures above are also
independent tests, not one end-to-end native two-relay partition.

### 2026-12-19 local binary receipt

Kernel 6.8.0-149-generic, x86_64. Four alternating trials of 250 successful
authenticated operations per binary (1,000 per version, warm-ups excluded).
Baseline was the published Node archive for public commit
`f489f75df67ab80c908f25a814288407271e474b`. The candidate executable
reported build 1260 and commit `fa7852a1c3509d3450534b7e096cc37b46039148`,
with executable SHA-256 `3d92ba121b8b31294eb8bcb21387c5aadba3ab70371aa339b3425388438c5119`.
This is binary-only evidence, without final candidate package acceptance.

| Metric (median of four trials) | Published 1.2.5.1 | Local 1.2.6.0 candidate |
| --- | ---: | ---: |
| Warm RSS, MiB | 34.27 | 34.61 |
| Final RSS, MiB | 36.24 | 36.21 |
| Final PSS, MiB | 36.23 | 36.21 |
| Latency p50, ms | 0.883 | 0.812 |
| Latency p95, ms | 92.216 | 86.994 |
| Latency p99, ms | 93.959 | 90.462 |
| HTTP request / response, bytes | 359 / 2,384 | 359 / 2,384 |

The host was shared and busy. The four trial p95 values ranged from 81.94–92.90 ms
and 82.10–93.50 ms respectively. Do not treat the small differences
as a regression or use this test to infer performance on other hardware.
