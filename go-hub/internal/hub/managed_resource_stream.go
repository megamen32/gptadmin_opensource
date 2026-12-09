package hub

import (
	"context"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/resourcewire"
)

type managedResourceExecutor interface {
	StreamManagedResource(context.Context, resourcewire.Request, func(resourcewire.Frame) error) error
}

func managedResourceCredentialRefLocked(parent *Agent, ref string) string {
	if parent == nil {
		return ""
	}
	for _, value := range sliceValue(parent.Meta["mcp_agents"]) {
		descriptor := mapValue(value)
		if firstString(descriptor, "ref") == ref && truthyAny(descriptor["enabled"]) {
			return firstString(descriptor, "catalog_config_digest")
		}
	}
	return ""
}

func (s *Server) managedResourceCredentialRef(target string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	child, ok := s.exposedAgentByIDLocked(target)
	if !ok {
		return ""
	}
	return managedResourceCredentialRefLocked(s.agents[firstString(child.Meta, "parent_server_id")], firstString(child.Meta, "child_ref"))
}

// StreamManagedResource is an internal Node composition seam, not an HTTP API.
// The connection handler must perform caller authorization before calling it.
func (s *Server) StreamManagedResource(ctx context.Context, req resourcewire.Request, emit func(resourcewire.Frame) error) error {
	if req.Target == "" || req.Ref == "" || req.Scope == "" || req.Instance == "" || req.PrincipalRef == "" || req.Correlation == "" || emit == nil {
		return &resourcewire.Error{Code: resourcewire.Auth}
	}
	s.connectionMu.Lock()
	valid := false
	for _, session := range s.connectionSessions {
		if !session.Closing && time.Now().Before(session.Expires) && session.Target == req.Target && session.Ref == req.Ref && session.Scope == req.Scope && session.Instance == req.Instance {
			valid = true
			break
		}
	}
	s.connectionMu.Unlock()
	if !valid {
		return &resourcewire.Error{Code: resourcewire.Auth}
	}
	s.mu.Lock()
	child, ok := s.exposedAgentByIDLocked(req.Target)
	parent := firstString(child.Meta, "parent_server_id")
	registered := s.localExecutors[parent] != nil && s.localExecutorTokens[parent] != ""
	agent := s.agents[parent]
	if !ok || !strings.HasPrefix(parent, "shell:") || agent == nil || !truthy(agent.Meta["approved"]) || agent.Status == "disabled" || firstString(child.Meta, "connection_instance") != req.Instance || managedResourceCredentialRefLocked(agent, req.Ref) != req.PrincipalRef {
		registered = false
	}
	executor, executorOK := s.nodeRuntime.(managedResourceExecutor)
	s.mu.Unlock()
	if !registered || !executorOK {
		return &resourcewire.Error{Code: resourcewire.Unsupported}
	}
	return executor.StreamManagedResource(ctx, req, emit)
}
