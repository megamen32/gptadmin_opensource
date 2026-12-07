package mcpclient

// MCPAppsExtension is the MCP Apps (SEP-1865) extension id. The executor only
// relays ui:// views and their tool _meta; the end client renders them. Children
// that gate UI tools on this capability therefore keep them visible through a
// Hub, whose own clients negotiate the extension independently.
const MCPAppsExtension = "io.modelcontextprotocol/ui"

// childClientCapabilities is the fixed capability set this relay advertises to
// child MCP servers. It returns a fresh value on every call.
func childClientCapabilities() map[string]any {
	return map[string]any{"extensions": map[string]any{
		MCPAppsExtension: map[string]any{"mimeTypes": []any{"text/html;profile=mcp-app"}},
	}}
}
