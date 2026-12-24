package hub

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

type genericRootTarget struct {
	Target string
	Tool   string
}

type genericRootPlan struct {
	Tools       []map[string]any
	ToolTargets map[string]genericRootTarget
}

func genericRootAlias(target, tool string) string {
	sum := sha256.Sum256([]byte(target + "\x00" + tool))
	return fmt.Sprintf("root_%x", sum[:16])
}

// planGenericRootTools never changes App eligibility or exposes an unselected tool.
func planGenericRootTools(profile AccessProfile, sources []childAppTools, reserved map[string]bool) genericRootPlan {
	plan := genericRootPlan{Tools: []map[string]any{}, ToolTargets: map[string]genericRootTarget{}}
	sorted := append([]childAppTools(nil), sources...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	for _, source := range sorted {
		for _, tool := range source.Tools {
			name := firstString(tool, "name")
			if !mountableTool(tool) || isAppTool(tool) || retiredRootTool(name) != nil || !rootToolSelected(profile, source.ID, name) {
				continue
			}
			alias := genericRootAlias(source.ID, name)
			if reserved[alias] || plan.ToolTargets[alias].Target != "" {
				continue
			}
			entry := cloneMap(tool)
			entry["name"] = alias
			entry["description"] = source.ID + "/" + name + ": " + firstString(tool, "description")
			plan.ToolTargets[alias] = genericRootTarget{source.ID, name}
			plan.Tools = append(plan.Tools, entry)
		}
	}
	return plan
}

func (s *Server) genericRootToolsForRequest(r *http.Request, appPlan appMountPlan) (genericRootPlan, map[string]Agent) {
	profile, bound := AccessProfileFromRequest(r)
	if !bound || profile.RootTools == nil || len(*profile.RootTools) == 0 {
		return genericRootPlan{}, nil
	}
	children, agents := s.appMountChildren(r, false)
	if agents == nil {
		agents = map[string]Agent{}
	}
	s.mu.Lock()
	visible := s.publicAgentsLocked(r)
	s.mu.Unlock()
	for _, agent := range visible {
		id := agent.AgentID
		if id != "hub" && !strings.HasPrefix(id, "shell:") && !strings.HasPrefix(id, "file:") && !strings.HasPrefix(id, "control:") {
			continue
		}
		if childSearchUnreachable(agent) || !profileAllowsTarget(r, id) || !agentOwnerConnectionAllowed(r, agent) {
			continue
		}
		var definitions []map[string]any
		switch {
		case id == "hub":
			definitions = s.hubToolsForRequest(r)
		case strings.HasPrefix(id, "shell:"):
			definitions = shellTools()
		case strings.HasPrefix(id, "file:"):
			definitions = fileToolsForAgent(agent)
		case strings.HasPrefix(id, "control:"):
			definitions = controlTools(id)
		}
		allowed := []map[string]any{}
		for _, tool := range toolsForRequest(r, id, definitions) {
			name := firstString(tool, "name")
			if !rootToolSelected(profile, id, name) || authorizeToolCall(r, id, name) != nil {
				continue
			}
			if id == "hub" && (retiredRootTool(name) != nil || containsString(publicCatalogNames, name) || name == "execute" || name == "callMcpTool" || name == "call_mcp_tool" || name == "code_exec" || name == exposeToolName && !s.requestHasAdminRole(r)) {
				continue
			}
			allowed = append(allowed, tool)
		}
		if len(allowed) != 0 {
			children = append(children, childAppTools{ID: id, Tools: allowed})
			agents[id] = agent
		}
	}
	reserved := rootReservedNames(r)
	for name := range appPlan.ToolChild {
		reserved[name] = true
	}
	return planGenericRootTools(profile, children, reserved), agents
}
