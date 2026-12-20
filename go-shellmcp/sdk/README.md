# Go SDK initial contract

The first additive wrapper at `go-shellmcp/sdk` reuses the same Streamable
HTTP MCP client used by the daemon. The executor half already exists at
`go-shellmcp/runtime`; an embedding application can construct that runtime
and use the public SDK from the same process, without launching a second
protocol implementation. The wrapper deliberately does not own pairing,
a MeshD connection, or authentication configuration.

```go
// endpoint and credential are supplied by the host application.
client, err := sdk.NewClient(sdk.ClientConfig{
    Endpoint: endpoint,
    BearerToken: credential,
})
if err != nil {
    return err
}
defer client.Close()
result, err := client.CallTool(ctx, "system_info", nil)
```

A transport error is not proof of no effect. The wrapper does not re-send a
tool call when the session is lost. After native delivery is wired, recover
the exact operation through the shared durable receipt API rather than
sending a second call. The model still only emits standard MCP tool calls.

## Next stages and API ownership

- Expose the same selected enrolled target, invocation, cancellation and
  durable receipt API to stdio and Go. Pairing belongs to the existing node
  service and is not reimplemented in SDK clients.
- Publish one versioned Rust mesh-core facade for lifecycle, pairing, call
  and receipt. Python wraps this facade; it does not implement its own
  transport, authorization, retries or receipt store. Go reaches the same
  service through the common local API without requiring Python.
- The CLI should adapt shared results/errors into one versioned JSON result
  format and document stable exit codes. The current CLI supports `--json`
  on selected commands only; all-command coverage is not yet asserted.
- A breaking Go API change requires a major module version and consumer
  compatibility checks. The final acceptance example must start a node,
  pair and call a harmless tool through the real native path in about 30
  lines. The current HTTP example and black-box tests are a first slice.
