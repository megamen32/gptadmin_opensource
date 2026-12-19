# Joined OAuth native-v1 QA

Run `bash docs/qa/fixtures/native-v1-wire/hub-handoff/run.sh` from an
isolated Linux checkout with warm pinned modules, non-root and `strace`.
The runner supplies a temporary alternate module file and Go overlays.
It does not change ordinary Hub or ShellMCP sources, modules, configuration,
or release behavior. It needs the sibling shared verifier and the native
consumer/authority QA overlays.

The live Hub Handler authenticates a disposable OAuth operator and checks
the existing action ACL against the exact verified, literal argv projection.
The test transport intentionally loses the first complete MCP reply and
resubmits the same bytes and signed operation ID once. The request reserves
one durable job. Its original owner polls the exact sealed bytes privately.
The same native executor verifies the signed operation and independently
installed versioned owner Rights and runs the one registered inert argv
fixture. The retry of executor consumption reads its original persisted
receipt. The Hub finalizes the exact same receipt ID, caller and result.
The separate custody test verifies the identical opaque bytes after reopening
the store, and the fresh owner does not reissue the original offer.

The syscall trace covers the combined test process and children. The test
transport deliberately uses no real sockets; zero observed IPv4/IPv6
connect/send attempts checks the fixture and the actual executor, not a
packet study, fleet claim, new transport, or public support for signed commands.
Ordinary production ingress continues to refuse the private marker.
