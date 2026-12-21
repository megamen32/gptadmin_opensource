package server

import (
	"context"
	"encoding/json"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/connectstdio"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

// A MeshD peer is not a verified Hub profile. Personal connections require
// the owner-authenticated HTTP lifecycle even when the host approves a ref.
func pairedDefinitionAllowed(agent supervisor.Agent, grant connectstdio.Grant) bool {
	if !agent.Enabled || agent.Ref != grant.ManagedRef || agent.OwnerProfileID != "" {
		return false
	}
	for _, name := range grant.Tools {
		if !childToolAllowed(agent, name) {
			return false
		}
	}
	return true
}

// BindPairedChild pins the registry definition at approval and the client
// generation at installation. A replacement under the same ref needs approval.
func (s *Server) BindPairedChild(grant connectstdio.Grant) (connectstdio.Grant, error) {
	if s.cfg.LocalAuthorityConfig != "" || s.supervisor == nil || s.childMCP == nil || grant.ManagedRef == "" || grant.Validate(nil) != nil {
		return connectstdio.Grant{}, connectstdio.ErrDenied
	}
	grant.Generation = s.childMCP.Generation(grant.ManagedRef)
	agent, err := s.supervisor.Agent(grant.ManagedRef)
	if err != nil || !pairedDefinitionAllowed(agent, grant) {
		return connectstdio.Grant{}, connectstdio.ErrDenied
	}
	revision := supervisor.ConfigRevision(agent)
	if grant.ConfigRevision != "" && grant.ConfigRevision != revision {
		return connectstdio.Grant{}, connectstdio.ErrDenied
	}
	grant.ConfigRevision = revision
	return grant, nil
}

func (s *Server) ClosePairedChild(ref, scope string) error {
	return s.childMCP.CloseScope(ref, scope)
}

func (s *Server) pairedChild(ctx context.Context, scope string, grant connectstdio.Grant, id json.RawMessage, call *toolCallParams, op *pairedOperation) any {
	denied := mcpError(id, -32003, connectstdio.ErrDenied.Error())
	if mcpclient.ValidateScope(scope) != nil || s.childMCP == nil || s.supervisor == nil || s.childMCP.Generation(grant.ManagedRef) != grant.Generation {
		return denied
	}
	agent, err := s.supervisor.Agent(grant.ManagedRef)
	if err != nil || !pairedDefinitionAllowed(agent, grant) || supervisor.ConfigRevision(agent) != grant.ConfigRevision {
		return denied
	}
	ctx = mcpclient.WithExpectedGeneration(ctx, grant.Generation)
	timeout := time.Duration(s.cfg.ExecTimeout) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Never return upstream transport errors or start OAuth on the guest's behalf.
	failed := mcpError(id, -32000, "managed MCP request failed")
	if call == nil {
		catalog, err := s.childMCP.ListToolsScoped(ctx, agent, scope)
		if err != nil {
			return failed
		}
		tools := make([]map[string]any, 0, len(grant.Tools))
		for _, tool := range catalog {
			if name, _ := tool["name"].(string); grant.Allows(name) {
				tools = append(tools, tool)
			}
		}
		return mcpResponse(id, mcpCacheable(map[string]any{"tools": tools}, 0, "private"))
	}
	if validatePTYServiceControl(agent, call.Name, call.Arguments, shell.CheckSelfServiceControl) != nil ||
		s.auditChildInvocation(ctx, agent.Ref, call.Name, call.Arguments, scope) != nil {
		return denied
	}
	response := s.pairedInvoke(ctx, id, op, func() any {
		result, err := s.childMCP.CallToolScoped(ctx, agent, call.Name, call.Arguments, scope)
		if err != nil {
			return nil // The child may have executed before losing its reply.
		}
		return mcpResponse(id, result)
	})
	if s.childMCP.Generation(grant.ManagedRef) != grant.Generation {
		return denied
	}
	return response
}
