# MCP 2026-07-28 smoke gate

This is a narrow, fail-closed real-process smoke gate, **not** the official
conformance suite or a complete release gate. It launches both the unified
Node and the standalone executor with throwaway directories and credentials;
no installed service or existing OAuth grant is used. It checks a pre-2026
client's initialization and read, a per-request-metadata modern client's
discovery and read, denial of a wrong bearer, and rejection of a mismatched
modern routing header. Both roles and all checks must pass. It refuses to pass
without an effective cgroup v2 memory limit of at most 1 GiB. CPU time and
peak RSS are per-process smoke measurements, not load or aggregate budgets.

Build the two candidate binaries, create `.tmp`, then run in a disposable cgroup
with one CPU and 1 GiB (example on a Linux host with systemd and sudo):

```sh
mkdir -p .tmp/mcp-modern-conformance
go build -C go-hub -o ../.tmp/mcp-modern-conformance/gptadmin-node ./cmd/gptadmin-node
go build -C go-shellmcp -o ../.tmp/mcp-modern-conformance/shellmcp ./cmd/shellmcp-go
sudo systemd-run --wait --pipe --collect --property=User="$USER" --property=WorkingDirectory="$PWD" --property=MemoryMax=1G --property=CPUQuota=100% /usr/bin/python3 tests/e2e/mcp_modern_conformance.py --node .tmp/mcp-modern-conformance/gptadmin-node --standalone .tmp/mcp-modern-conformance/shellmcp
python3 -m unittest discover -s tests/e2e -p 'mcp_modern_conformance_test.py'
```

The official [conformance suite](https://github.com/modelcontextprotocol/conformance)
lists the frozen `2026-07-28` scenarios with `conformance list --requirements
2026-07-28`. Its server runner has no bearer-header option; running it against
these authenticated endpoints requires an isolated, credential-injecting local
transport. This smoke gate does not run that suite. It also does not test
cross-principal data isolation, resource URI operations, subscriptions, tasks,
restart, load, or child-client direction. A passing result must not be used to
claim those behaviors or full MCP conformance.
