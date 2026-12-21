# Embedded executor and MeshD client (v1)

Build [paired-stdio](../../../examples/paired-stdio/main.go) from `go-shellmcp`
with `go build ./examples/paired-stdio`. An external application can use
`go mod edit -replace github.com/megamen32/gptadmin/go-shellmcp=/path/to/go-shellmcp`
and `go get github.com/megamen32/gptadmin/go-shellmcp/sdk/mesh/v1`.
No Hub checkout or workspace is required.

`node := mesh.NewNode(socket, cfg)` creates the ShellMCP executor in the host
process. Defer `node.Close()` and use `node.ServeMCPStdio(ctx, in, out)` only
on trusted local streams: this is the daemon's local interface, not a network
listener. `node.Pair(ctx, ticket)` opens an outbound client connection and
does not grant peers access to that executor.

Both machines must already belong to the same signed MeshD roster.
On the host, configure `bezhands-pair` and the target service in MeshD.
`Invite` takes the guest's public ID, an absolute pairing socket path and
a lifetime in seconds. Its callback must deliver the ticket and return
before waiting for the guest. Compare the three returned words on both ends.

The example reads the guest socket from `GPTADMIN_MESH_CORE_SOCKET` and a
single-use ticket from `QA_INVITATION`. It accepts newline-delimited MCP on
stdin, writes replies to stdout and prints confirmation words on stderr.
`Pair` keeps the connection in memory. `Connection.Save` explicitly adds it
to an existing CLI configuration directory. Neither operation grants a role.

`Connection.Stdio` stops on transport failure without retrying a tool call.
The caller owns the streams and must close a blocking input on cancellation.
`tests/e2e/node/direct_stdio_mesh.py` runs the same initialize, discovery
and echo contract against the CLI and the embedded client with two MeshD processes.
Breaking changes require a new major import path.
