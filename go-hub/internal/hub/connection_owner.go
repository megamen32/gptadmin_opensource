package hub

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

type personalRootKey struct{}

func personalProfile(r *http.Request) (AccessProfile, bool) {
	if p, ok := AccessProfileFromRequest(r); ok || r == nil {
		return p, ok
	}
	p, _ := r.Context().Value(personalRootKey{}).(AccessProfile)
	return p, p.ID != ""
}

func (s *Server) personalChildRequest(r *http.Request, child Agent) *http.Request {
	if r == nil || !isChildMCPAgent(child) || firstString(child.Meta, "owner_profile_id") == "" || !agentOwnerProfileAllowed(r, child) || !profileAllowsTarget(r, child.AgentID) {
		return r
	}
	if _, exists := r.Context().Value(connectionContextKey{}).(connectionScope); exists {
		return r
	}
	p, _ := r.Context().Value(personalRootKey{}).(AccessProfile)
	if p.ID != firstString(child.Meta, "owner_profile_id") || intFromAny(child.Meta["connection_scopes_version"]) < 1 || firstString(child.Meta, "connection_instance") == "" || child.Transport != "streamable-http" {
		return r
	}
	sess, err := s.modernConnection(child, connectionPrincipal(r))
	if err != nil {
		return r
	}
	scope := connectionScope{Target: child.AgentID, Key: sess.Scope, Instance: sess.Instance}
	return r.WithContext(context.WithValue(r.Context(), connectionContextKey{}, scope))
}

// Only the next authorized root request may create a replacement. A late
// failure must never evict another principal or a newer connection.
func (s *Server) retirePersonalCatalogScope(r *http.Request, child Agent) {
	scope, ok := r.Context().Value(connectionContextKey{}).(connectionScope)
	if !ok || scope.Key == "" || scope.Target != child.AgentID || firstString(child.Meta, "owner_profile_id") == "" {
		return
	}
	id := modernConnectionID(child, connectionPrincipal(r))
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	if sess := s.connectionSessions[id]; sess.Scope == scope.Key && !sess.Closing && sess.Instance == scope.Instance {
		delete(s.connectionSessions, id)
	}
}

func connectionOwnerRPCError() map[string]any {
	return map[string]any{"code": -32003, "message": "personal MCP requires its exact owner profile and managed HTTP connection"}
}

func agentOwnerConnectionAllowed(r *http.Request, agent Agent) bool {
	if !agentOwnerProfileAllowed(r, agent) {
		return false
	}
	if firstString(agent.Meta, "owner_profile_id") == "" {
		return true
	}
	if r == nil {
		return false
	}
	scope, exists := r.Context().Value(connectionContextKey{}).(connectionScope)
	return exists && scope.Target == agent.AgentID && scope.Key != "" && scope.Instance != ""
}

func agentOwnerProfileAllowed(r *http.Request, agent Agent) bool {
	owner := firstString(agent.Meta, "owner_profile_id")
	if owner == "" {
		return true
	}
	profile, verified := personalProfile(r)
	if !verified || profile.ID != owner || connectionPrincipal(r) == "" {
		return false
	}
	if enabled, specified := agent.Meta["enabled"]; specified && !truthyAny(enabled) {
		return false
	}
	return true
}

// The parent ShellMCP facade is a separate route to the same child. Resolve
// its authoritative descriptor before a caller can create any execution job.
func (s *Server) authorizeMCPConnectionOwner(r *http.Request, target, tool string, args map[string]any) error {
	// Control and shell facades reach the same child registry and must apply
	// the same private-owner fence before any executor job is created.
	if strings.HasPrefix(target, "control:") && target != "control:hub" {
		target = "shell:" + strings.TrimPrefix(target, "control:")
	}
	// Definition maintenance is an explicit administrative operation, never
	// authority to execute a personal user's tools with a different profile.
	if tool == "mcp_manage" && r != nil {
		legacyOwner := s.cfg.CtlToken != "" && s.legacyCtlTokenAllowed() &&
			strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") == s.cfg.CtlToken
		if legacyOwner || s.requestHasAdminRole(r) {
			return nil
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.HasPrefix(target, "shell:") {
		switch tool {
		case "mcp_tools", "mcp_call", "mcp_request", "mcp_connection_close", "mcp_manage":
		default:
			return nil
		}
		ref := strings.TrimSpace(firstString(args, "ref"))
		if tool == "mcp_manage" && firstString(args, "action") == "upsert" {
			if configuredRef := strings.TrimSpace(firstString(mapValue(args["config"]), "ref")); configuredRef != "" {
				ref = configuredRef
			}
		}
		parent := s.agents[target]
		if parent == nil || ref == "" {
			return nil
		}
		// Removal from discovery must not turn a personal connection into a
		// shared parent-facade route while the executor may still serve the ref.
		if owner := firstString(mapValue(parent.Meta["membership_catalog_owners"]), ref); owner != "" {
			child := Agent{AgentID: "mcp:" + target + ":" + ref, Meta: map[string]any{"owner_profile_id": owner}}
			if !agentOwnerConnectionAllowed(r, child) {
				return errors.New("personal MCP requires its exact owner profile")
			}
		}
		for _, raw := range sliceValue(parent.Meta["mcp_agents"]) {
			descriptor := mapValue(raw)
			if firstString(descriptor, "ref") == ref && firstString(descriptor, "owner_profile_id") != "" {
				child := Agent{AgentID: "mcp:" + target + ":" + ref, Meta: descriptor}
				if !agentOwnerConnectionAllowed(r, child) {
					return errors.New("personal MCP requires its exact owner profile")
				}
			}
		}
		return nil
	}
	child, exists := s.exposedAgentByIDLocked(target)
	if exists && !agentOwnerConnectionAllowed(r, child) {
		return errors.New("personal MCP requires its exact owner profile")
	}
	return nil
}
