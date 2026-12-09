package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
)

// mcpAppsExtension is the MCP Apps (SEP-1865) extension id.
const mcpAppsExtension = "io.modelcontextprotocol/ui"

// childResourceMethods are the read-only MCP requests a public child endpoint
// forwards to its owning executor through mcp_request. MCP Apps hosts read
// ui:// views here, so the child's own result (including _meta.ui) is returned
// unchanged.
var childResourceMethods = map[string]bool{"resources/list": true, "resources/templates/list": true, "resources/read": true}

// childResourceArguments is the pure mcp_request argument shape for one child.
func childResourceArguments(ref, method string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{"ref": ref, "method": method, "params": params}
}

// childResourceResult extracts the child's native JSON-RPC result from an
// executor receipt. ok is false when the receipt carries no result.
func childResourceResult(raw map[string]any) (map[string]any, bool) {
	child := childMCPResponse(raw)
	result := mapValue(child["result"])
	return result, len(result) > 0
}

func (s *Server) childMCPResourceRequest(r *http.Request, agent Agent, method string, params map[string]any) (any, any) {
	if !childResourceMethods[method] {
		return nil, map[string]any{"code": -32601, "message": method + " is not forwarded to child MCPs"}
	}
	parent := firstString(agent.Meta, "parent_server_id")
	ref := firstString(agent.Meta, "child_ref")
	if isLogicalBrowserAgent(agent) {
		return nil, map[string]any{"code": -32601, "message": method + " is not supported by this browser target"}
	}
	args := childConnectionArguments(r, agent, childResourceArguments(ref, method, params))
	var raw map[string]any
	body, err := json.Marshal(map[string]any{"target": parent, "tool": "mcp_request", "arguments": args})
	if err != nil {
		return nil, map[string]any{"code": -32602, "message": "invalid child resource request"}
	}
	peer := httptest.NewRecorder()
	if s.forwardNodePeerCall(peer, r, parent, body) {
		if json.Unmarshal(peer.Body.Bytes(), &raw) != nil || raw == nil {
			return nil, map[string]any{"code": -32000, "message": "invalid node peer receipt"}
		}
		if peer.Code >= 400 {
			raw["status"] = "failed"
		}
		if result := mapValue(raw["result"]); len(result) > 0 && raw["response"] == nil {
			raw["response"] = result
		}
	} else {
		raw = s.callShellToolWithTraceParent(parent, "mcp_request", args, false, s.cfg.DefaultTimeout, requestTraceID(r), requestTraceParent(r))
	}
	if firstString(raw, "status") == "failed" || truthy(raw["background"]) {
		return unwrapMCPUpstream(raw)
	}
	result, ok := childResourceResult(raw)
	if !ok {
		return nil, map[string]any{"code": -32000, "message": "child MCP returned no " + method + " result", "data": map[string]any{"server_id": agent.AgentID}}
	}
	return result, nil
}
