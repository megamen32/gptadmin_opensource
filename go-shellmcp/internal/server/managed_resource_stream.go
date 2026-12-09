package server

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
	"github.com/megamen32/gptadmin/go-shellmcp/resourcewire"
)

// StreamManagedResource is installed only through Node composition; it is not
// registered as an executor tool or an HTTP endpoint.
func (s *Server) StreamManagedResource(ctx context.Context, req resourcewire.Request, emit func(resourcewire.Frame) error) error {
	if req.Ref == "" || req.Scope == "" || req.Instance == "" || req.PrincipalRef == "" || req.Correlation == "" || (len(req.ResourceURIs) == 0 && !req.ResourceListChanged) || len(req.ResourceURIs) > 128 || emit == nil || mcpclient.ValidateScope(req.Scope) != nil {
		return &resourcewire.Error{Code: resourcewire.Auth}
	}
	agent, err := s.supervisor.Agent(req.Ref)
	if err != nil || !agent.Enabled || req.Target != "mcp:shell:"+s.cfg.Name+":"+req.Ref {
		return &resourcewire.Error{Code: resourcewire.Offline}
	}
	generation := s.childMCP.Generation(req.Ref)
	if req.Instance != s.mcpConnectionInstanceAt(req.Ref, generation) || req.PrincipalRef != mcpCatalogConfigDigest(agent) {
		return &resourcewire.Error{Code: resourcewire.Auth}
	}
	if agent.Transport != "streamable-http" || agent.ProtocolVersion != "2026-07-28" || agent.ProtocolAdapter != "" {
		return &resourcewire.Error{Code: resourcewire.Unsupported}
	}
	for _, uri := range req.ResourceURIs {
		if strings.TrimSpace(uri) == "" || len(uri) > 4096 {
			return &resourcewire.Error{Code: resourcewire.Auth}
		}
	}
	filter := map[string]any{}
	if len(req.ResourceURIs) > 0 {
		filter["resourceSubscriptions"] = req.ResourceURIs
	}
	if req.ResourceListChanged {
		filter["resourcesListChanged"] = true
	}
	params := map[string]any{"notifications": filter, "_meta": req.Metadata}
	ctx = mcpclient.WithExpectedGeneration(ctx, generation)
	err = s.childMCP.ListenResourceScoped(ctx, agent, req.Scope, params, func(id int64, data []byte) error {
		current, currentErr := s.supervisor.Agent(req.Ref)
		if currentErr != nil || !current.Enabled || s.childMCP.Generation(req.Ref) != generation || mcpCatalogConfigDigest(current) != req.PrincipalRef {
			return &resourcewire.Error{Code: resourcewire.Auth}
		}
		var message struct {
			Method string `json:"method"`
		}
		if json.Unmarshal(data, &message) != nil {
			return &resourcewire.Error{Code: resourcewire.Gap}
		}
		kind := "event"
		if message.Method == "notifications/subscriptions/acknowledged" {
			kind = "ack"
		}
		return emit(resourcewire.Frame{Kind: kind, Correlation: req.Correlation, UpstreamID: id, Data: data})
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if mcpclient.IsAuthorizationRequired(err) || mcpclient.IsResourceStreamForbidden(err) {
		return &resourcewire.Error{Code: resourcewire.Auth}
	}
	if mcpclient.IsResourceStreamOffline(err) {
		return &resourcewire.Error{Code: resourcewire.Offline}
	}
	if mcpclient.IsResourceStreamUnsupported(err) {
		return &resourcewire.Error{Code: resourcewire.Unsupported}
	}
	if typed, ok := err.(*resourcewire.Error); ok {
		return typed
	}
	if err != nil {
		return &resourcewire.Error{Code: resourcewire.Gap}
	}
	return nil
}
