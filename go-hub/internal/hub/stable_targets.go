package hub

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Short IDs are derived from the existing enrolled identity, never the route
// name. Legacy routes without identity metadata stay canonical until enrolled.
// Dispatch, jobs and approvals use canonical addresses. Saved profile grants
// may bind their addresses to the full identity digest across a rename.
func shortTargetFromAgents(target string, agents map[string]Agent) string {
	identity := fullTargetIdentityFromAgents(target, agents)
	if identity == "" {
		return target
	}
	return identity[:13]
}

// Authorization uses the full digest; the shortened form is only a route hint.
func fullTargetIdentityFromAgents(target string, agents map[string]Agent) string {
	prefix, parent, ref := "", target, ""
	switch {
	case strings.HasPrefix(target, "shell:"):
		prefix = "h"
	case strings.HasPrefix(target, "file:"):
		prefix = "f"
		parent = "shell:" + strings.TrimPrefix(target, "file:")
	case strings.HasPrefix(target, "control:") && target != "control:hub":
		prefix = "k"
		parent = "shell:" + strings.TrimPrefix(target, "control:")
	case strings.HasPrefix(target, "mcp:"):
		child, ok := agents[target]
		if !ok {
			return ""
		}
		parent = firstString(child.Meta, "parent_server_id")
		ref = firstString(child.Meta, "child_ref")
		if parent == "" || ref == "" {
			return ""
		}
		prefix = "c"
	default:
		return ""
	}
	host, ok := agents[parent]
	if !ok {
		return ""
	}
	serverID, fingerprint := firstString(host.Meta, "server_id"), firstString(host.Meta, "fingerprint")
	return targetIdentityFromPhysical(prefix, serverID, fingerprint, ref)
}

func targetIdentityFromPhysical(prefix, serverID, fingerprint, ref string) string {
	if serverID == "" || fingerprint == "" {
		return ""
	}
	// JSON tuple supplies unambiguous framing; no new identity or alias store.
	encoded, _ := json.Marshal([]string{"gptadmin-target-v1", prefix, serverID, fingerprint, ref})
	sum := sha256.Sum256(encoded)
	return fmt.Sprintf("%s%x", prefix, sum[:])
}

func targetAgentMap(agents []Agent) map[string]Agent {
	out := make(map[string]Agent, len(agents))
	for _, a := range agents {
		out[a.AgentID] = a
	}
	return out
}

func targetTitle(target string, agents map[string]Agent) string {
	switch target {
	case "hub":
		return "Bez Hands Server"
	case "control:hub":
		return "Hub control"
	}
	if agent, ok := agents[target]; ok {
		return agent.Name
	}
	return ""
}

func (s *Server) shortTarget(target string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return shortTargetFromAgents(target, targetAgentMap(s.publicAgentsLocked(nil)))
}

func (s *Server) canonicalPublicTarget(target string) (string, error) {
	shellName, shellAddress := strings.CutPrefix(target, "shell:")
	if (strings.Contains(target, ":") && (!shellAddress || !isFleetShortShellName(shellName))) ||
		target == "hub" || target == "" {
		return target, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if shellAddress && s.agents[target] != nil {
		return target, nil
	}
	agents := targetAgentMap(s.publicAgentsLocked(nil))
	if shellAddress {
		// Never redirect an exact registry ID, irrespective of its state.
		if _, exact := agents[target]; exact {
			return target, nil
		}
		return resolveFleetShortShellName(agents, target, shellName)
	}
	found := ""
	for _, a := range agents {
		if a.AgentID != target && shortTargetFromAgents(a.AgentID, agents) != target {
			continue
		}
		if found != "" && found != a.AgentID {
			return "", fmt.Errorf("ambiguous target %q", target)
		}
		found = a.AgentID
	}
	if found != "" {
		return found, nil
	}
	// Name pass: registry name, human label, or the disambiguated
	// name@host form. Several matches list their candidate ids instead of
	// answering "unknown", so the caller can pick one.
	name, host, hasHost := strings.Cut(target, "@")
	candidates := make([]string, 0, 2)
	candidatesShort := make([]string, 0, 2)
	for _, a := range agents {
		if a.Name == "" || !strings.EqualFold(a.Name, name) && !strings.EqualFold(a.Label, name) {
			continue
		}
		if hasHost && !strings.EqualFold(machineHostForID(a.AgentID), host) && !strings.EqualFold(firstString(a.Meta, "hostname"), host) {
			continue
		}
		candidates = append(candidates, a.AgentID)
		candidatesShort = append(candidatesShort, machineShortName(a))
	}
	switch len(candidates) {
	case 0:
		if isFleetShortShellName(target) {
			return resolveFleetShortShellName(agents, target, target)
		}
		return target, nil // ordinary target validation reports unknown names
	case 1:
		return candidates[0], nil
	default:
		parts := make([]string, 0, len(candidates))
		for i, id := range candidates {
			parts = append(parts, fmt.Sprintf("%s (%s)", id, candidatesShort[i]))
		}
		return "", fmt.Errorf("ambiguous target %q; candidates: %s", target, strings.Join(parts, ", "))
	}
}

func (s *Server) normalizePublicTargetArgs(args map[string]any) error {
	for _, key := range []string{"target", "server_id", "agent_id"} {
		value, ok := args[key].(string)
		if !ok || value == "" {
			continue
		}
		canonical, err := s.canonicalPublicTarget(value)
		if err != nil {
			return err
		}
		args[key] = canonical
	}
	return nil
}

func (s *Server) authorizePublicFacade(r *http.Request, name string, args map[string]any) error {
	if err := s.normalizePublicTargetArgs(args); err != nil {
		return err
	}
	return authorizeFacadeCall(r, name, args)
}

// Only routing descriptors are rewritten; arbitrary tool results, schemas,
// arguments and stored references must never be recursively transformed.
func (s *Server) compactTargetDescriptors(name string, value any) any {
	switch name {
	case "schema", "list_mcp_tools", "listMcpTools", "discover", "list_mcp_servers", "listMcpServers", "search":
	default:
		return value
	}
	s.mu.Lock()
	agents := targetAgentMap(s.publicAgentsLocked(nil))
	s.mu.Unlock()
	shortTarget := func(target string) string { return shortTargetFromAgents(target, agents) }
	out, ok := value.(map[string]any)
	if !ok {
		return value
	}
	switch name {
	case "schema", "list_mcp_tools", "listMcpTools":
		out = cloneMap(out)
		if id := firstString(out, "server_id"); id != "" {
			short := shortTarget(id)
			out["server_id"] = short
			if short != id {
				if agent, ok := agents[id]; ok && agent.Name != "" {
					out["target_title"] = agent.Name
				}
			}
		}
	case "discover", "list_mcp_servers", "listMcpServers":
		out = cloneMap(out)
		rows := []any{}
		for _, v := range outputRows(out["servers"]) {
			row := cloneMap(mapValue(v))
			id := firstString(row, "server_id")
			short := shortTarget(id)
			row["server_id"] = short
			if short != id {
				if agent, ok := agents[id]; ok && agent.Name != "" {
					row["target_title"] = agent.Name
				}
			}
			if strings.HasPrefix(id, "mcp:") {
				parts := strings.Split(id, ":")
				if len(parts) >= 3 {
					row["host"] = parts[len(parts)-2]
				}
			}
			rows = append(rows, row)
		}
		out["servers"] = rows
	case "search":
		out = cloneMap(out)
		rows := []any{}
		for _, v := range outputRows(out["results"]) {
			row := cloneMap(mapValue(v))
			if id := firstString(row, "target"); id != "" {
				short := shortTarget(id)
				row["target"] = short
				if title := targetTitle(id, agents); title != "" {
					row["target_title"] = title
				}
			}
			if ref := mapValue(row["schema_ref"]); len(ref) > 0 {
				ref = cloneMap(ref)
				ref["target"] = shortTarget(firstString(ref, "target"))
				row["schema_ref"] = ref
			}
			rows = append(rows, row)
		}
		out["results"] = rows
	}
	return out
}
