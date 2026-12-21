# Two NATs: stdio fault comparison, 21 December 2026

Two Linux clients, each behind a separate outbound-only masquerading router,
used a private iroh-relay 1.5.0 on the simulated WAN. Both routers dropped
forwarded UDP. Each run started with an ordinary MCP echo. The service counted
entries before returning a result. No public discovery or Hub was reachable.

| Fault | BezHands 1271 candidate | mcpmesh 0.58.0 (`555dc1d`) |
| --- | --- | --- |
| Stop relay after service entry | One entry, no successful result. A fresh call succeeded after relay restart. | One entry, no MCP reply within 12 s. Recovery not measured. |
| Revoke at host before returning the result | Host acknowledged in 34 ms. No successful result, subsequent request did not reach service. | Host CLI returned in 47 ms. One entry, no MCP reply within 12 s. |
| Stop receiving daemon before call on open connection | No entry. CLI exited with `task_outcome_unknown`. | No entry. No MCP reply within 12 s. |

Single observations, not latency percentiles. The revocation timers cover
different interfaces (local MeshD API vs upstream CLI). Both services had
already begun work at revocation. Neither missing response proves cancellation.
The offline result describes the client-visible outcome; only the fixture
could check the absence of execution.

Run each command inside a fresh `unshare -n` with Linux network administration
privileges. Use absolute paths, pre-populated Go module cache and disposable
working storage. Build the upstream binary with `cargo build --locked --bin
mcpmesh` at `555dc1d6a6a5d429729898d508f5068cdc0e2794`.

```sh
python3 -B tests/e2e/node/direct_stdio_mesh.py --node "$NODE" --mesh "$MESH" --nat --guest --relay "$RELAY"
python3 -B tests/e2e/node/direct_stdio_mesh.py --node "$NODE" --mesh "$MESH" --nat --guest --relay "$RELAY" --offline
python3 -B tests/e2e/node/compare_stdio_nat.py "$MCPMESH" "$RELAY" revoke
python3 -B tests/e2e/node/compare_stdio_nat.py "$MCPMESH" "$RELAY" disconnect
python3 -B tests/e2e/node/compare_stdio_nat.py "$MCPMESH" "$RELAY" offline
```

Separately, `--nat` alone passed direct CLI and Go SDK echo with signed
public endpoint hints, no relay, and every fiftieth outgoing UDP packet
dropped on the client router. This covers port-preserving NAT, not arbitrary
port translation, automatic public endpoint discovery or physical WAN tests.
