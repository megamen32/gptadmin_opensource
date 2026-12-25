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
var childResourceMethods = map[string]bool{"resources/list": true, "resources/templates/list": true, "resources/read": true,
	"prompts/list": true, "prompts/get": true, "completion/complete": true}

// childForwardedParams keeps the fields that the method defines, so a client's
// own metadata does not reach the child as if the executor had written it.
func childForwardedParams(method string, params map[string]any) map[string]any {
	fields := map[string][]string{"prompts/get": {"name", "arguments"}, "completion/complete": {"ref", "argument", "context"}}[method]
	if fields == nil {
		fields = []string{"cursor"}
	}
	out := map[string]any{}
	for _, field := range fields {
		if value, ok := params[field]; ok {
			out[field] = value
		}
	}
	return out
}

// childOptionalList answers for a child that has no such feature: a client
// asks for prompts and templates on connecting, so that is not a failure.
func childOptionalList(method string) map[string]any {
	switch method {
	case "prompts/list":
		return map[string]any{"prompts": []any{}}
	case "resources/templates/list":
		return map[string]any{"resourceTemplates": []any{}}
	case "completion/complete":
		return map[string]any{"completion": map[string]any{"values": []any{}}}
	}
	return nil
}

// childFeatureRequest forwards one prompt, template or completion request of a
// direct child endpoint. These methods read; none of them runs a tool.
func (s *Server) childFeatureRequest(r *http.Request, agent Agent, method string, params map[string]any, modern bool) (any, any) {
	releaseAuthAdmission(r)
	if !profileAllowsTarget(r, agent.AgentID) {
		return nil, map[string]any{"code": -32003, "message": "access profile denies this target"}
	}
	result, rpcErr := s.childMCPResourceRequest(r, agent, method, childForwardedParams(method, params))
	if rpcErr != nil {
		// An unreachable or failing child must not look like one with nothing to offer.
		empty := childOptionalList(method)
		if empty == nil || intFromAny(mapValue(rpcErr)["code"]) != -32601 {
			return nil, rpcErr
		}
		result = empty
	}
	if m, ok := result.(map[string]any); ok {
		return catalogResultForVersion(m, method, modern, 30000, "private"), nil
	}
	return result, nil
}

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
		if truthyAny(childMCPResponse(raw)["unsupported"]) {
			return nil, map[string]any{"code": -32601, "message": "this MCP server does not offer " + method}
		}
		if failure := childFailureText(childMCPResponse(raw)); failure != "" {
			return nil, map[string]any{"code": -32000, "message": failure}
		}
		return nil, map[string]any{"code": -32000, "message": "child MCP returned no " + method + " result", "data": map[string]any{"server_id": agent.AgentID}}
	}
	return result, nil
}
