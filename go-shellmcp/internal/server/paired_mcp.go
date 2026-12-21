package server

import (
	"context"
	"encoding/json"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/connectstdio"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// PairedMCP handles one request under a receiver-owned grant. The scope is
// unique to this grant installation, including after revoke and re-grant.
func (s *Server) PairedMCP(ctx context.Context, scope string, grant connectstdio.Grant, raw json.RawMessage, delivery ...connectstdio.Delivery) (any, error) {
	if s.cfg.LocalAuthorityConfig != "" || scope == "" {
		return nil, connectstdio.ErrDenied
	}
	if _, scoped := filesystemACLFromContext(ctx); scoped {
		return nil, connectstdio.ErrDenied
	}
	if err := grant.Validate(s.cfg.InspectRoots); err != nil {
		return nil, err
	}
	if err := connectstdio.Validate(raw); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	var method string
	if json.Unmarshal(fields["method"], &method) != nil {
		return nil, connectstdio.ErrInvalidFrame
	}
	id := fields["id"]
	if len(id) == 0 || string(id) == "null" {
		return nil, nil
	}
	if id[0] != '"' && id[0] != '-' && (id[0] < '0' || id[0] > '9') {
		return nil, connectstdio.ErrInvalidFrame
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	acl := &hub.FilesystemACL{
		Version: 1, ProfileID: "paired:" + scope, ProfileVersion: 1, RootsDigest: scope,
		ReadRoots: &grant.ReadRoots, WriteRoots: &grant.WriteRoots,
	}
	if grant.ManagedRef == "" {
		ctx = withFilesystemACL(ctx, acl)
	}
	var response any
	switch method {
	case "initialize", "server/discover":
		response, _ = s.handleMCPRequest(ctx, mcpRequest{Method: method, ID: id})
		if envelope, ok := response.(map[string]any); ok {
			if result, ok := envelope["result"].(map[string]any); ok {
				result["capabilities"] = map[string]any{"tools": map[string]any{"listChanged": false}}
				if grant.ManagedRef != "" {
					result["serverInfo"] = map[string]any{"name": grant.ManagedRef, "version": mcpProtocolVersion}
				}
			}
		}
	case "ping":
		response = mcpResponse(id, map[string]any{})
	case "tools/list":
		if grant.ManagedRef != "" {
			response = s.pairedChild(ctx, scope, grant, id, nil, nil)
			break
		}
		tools := make([]map[string]any, 0)
		for _, tool := range s.mcpToolsForContext(ctx) {
			if name, _ := tool["name"].(string); grant.Allows(name) {
				tools = append(tools, tool)
			}
		}
		response = mcpResponse(id, mcpCacheable(map[string]any{"tools": tools}, 0, "private"))
	case "tools/call":
		var call toolCallParams
		if json.Unmarshal(fields["params"], &call) != nil || !grant.Allows(call.Name) {
			return mcpError(id, -32003, connectstdio.ErrDenied.Error()), nil
		}
		acl.Tool = call.Name
		effect := pairedEffect(grant, call)
		var op *pairedOperation
		if effect {
			if len(delivery) != 1 {
				return mcpError(id, -32602, "missing_operation_id"), nil
			}
			var err error
			op, err = newPairedOperation(delivery[0], grant, raw, fields["params"], call)
			if err != nil {
				return mcpError(id, -32602, "invalid_operation_id"), nil
			}
		}
		if grant.ManagedRef != "" {
			response = s.pairedChild(ctx, scope, grant, id, &call, op)
			break
		}
		if effect && !pairedPathAllowed(ctx, call) {
			return mcpError(id, -32003, connectstdio.ErrDenied.Error()), nil
		}
		response = s.pairedInvoke(ctx, id, op, func() any {
			result, err := s.callMCPTool(ctx, call.Name, call.Arguments)
			if err != nil {
				return mcpError(id, -32000, err.Error())
			}
			return mcpResponse(id, result)
		})
	default:
		return mcpError(id, -32003, connectstdio.ErrDenied.Error()), nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	safe, err := s.filterOutput(response, "")
	if err != nil {
		return mcpError(id, -32603, "output withheld"), nil
	}
	return safe, nil
}
