package hub

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/effectschema"
)

// MCP Apps mounts: a child MCP that ships an MCP App (a tool whose
// _meta.ui.resourceUri names a ui:// view) is also reachable through the root
// GPTAdmin connector. Its app tools keep their original names and its views
// keep their ui:// URIs, so the child's own view code works unchanged. Calls
// are dispatched to the child endpoint logic, which applies the same
// authorization as /server/<child>/mcp.

// childAppTools is the cached tool catalog of one child, as planAppMounts sees it.
type childAppTools struct {
	ID    string
	Tools []map[string]any
}

// appMountPlan is the pure result of planning: what the root lists and how it routes.
type appMountPlan struct {
	Tools     []map[string]any
	ToolChild map[string]string // tool name -> child agent ID
	URIChild  map[string]string // ui:// URI -> child agent ID
}

// rootReservedToolNames are names the root facade answers itself even when it
// does not list them. A mounted tool never shadows one.
var rootReservedToolNames = []string{"execute", "callMcpTool", "call_mcp_tool", "code_exec", "render_gptadmin_dashboard", "renderGptadminDashboard", "resource_receipt"}

func toolUIMeta(tool map[string]any) map[string]any {
	return mapValue(mapValue(tool["_meta"])["ui"])
}

// toolUIResource returns the tool's view URI (current or deprecated flat key).
func toolUIResource(tool map[string]any) string {
	if uri := firstString(toolUIMeta(tool), "resourceUri"); strings.HasPrefix(uri, "ui://") {
		return uri
	}
	if uri := firstString(mapValue(tool["_meta"]), "ui/resourceUri"); strings.HasPrefix(uri, "ui://") {
		return uri
	}
	return ""
}

// toolUIVisibility returns only explicit visibility, not the protocol default.
func toolUIVisibility(tool map[string]any) []string {
	raw := sliceValue(toolUIMeta(tool)["visibility"])
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// isAppTool reports whether the root should mount the tool: it opens a view,
// or a view may call it. Model-only tools stay behind exec to keep the root
// catalog small.
func isAppTool(tool map[string]any) bool {
	if strings.HasPrefix(firstString(toolUIMeta(tool), "resourceUri"), "ui://") {
		return true
	}
	return containsString(toolUIVisibility(tool), "app")
}

// mountableTool rejects tools whose cached schema was truncated: the root must
// publish the child's exact inputSchema.
func mountableTool(tool map[string]any) bool {
	name := firstString(tool, "name")
	return name != "" && !truthy(mapValue(tool["inputSchema"])["schema_truncated"])
}

// planAppMounts is pure. Children are taken in ID order; the first child to
// claim a name or URI keeps it, and reserved names and URIs are never taken.
func planAppMounts(children []childAppTools, reservedNames, reservedURIs map[string]bool) appMountPlan {
	plan := appMountPlan{Tools: []map[string]any{}, ToolChild: map[string]string{}, URIChild: map[string]string{}}
	sorted := append([]childAppTools(nil), children...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	for _, child := range sorted {
		for _, tool := range child.Tools {
			name := firstString(tool, "name")
			if !isAppTool(tool) || !mountableTool(tool) || reservedNames[name] || retiredRootTool(name) != nil || plan.ToolChild[name] != "" {
				continue
			}
			uri := toolUIResource(tool)
			if uri != "" && (reservedURIs[uri] || (plan.URIChild[uri] != "" && plan.URIChild[uri] != child.ID)) {
				continue
			}
			plan.ToolChild[name] = child.ID
			if uri != "" {
				plan.URIChild[uri] = child.ID
			}
			plan.Tools = append(plan.Tools, cloneMap(tool))
		}
	}
	return plan
}

// appMountResources lists the mounted views for resources/list.
func appMountResources(plan appMountPlan) []map[string]any {
	uris := make([]string, 0, len(plan.URIChild))
	for uri := range plan.URIChild {
		uris = append(uris, uri)
	}
	sort.Strings(uris)
	out := make([]map[string]any, 0, len(uris))
	for _, uri := range uris {
		out = append(out, map[string]any{"uri": uri, "name": uri, "mimeType": "text/html;profile=mcp-app"})
	}
	return out
}

func rootReservedNames(r *http.Request) map[string]bool {
	reserved := map[string]bool{}
	for _, name := range rootReservedToolNames {
		reserved[name] = true
	}
	for _, tool := range appsSDKTools() {
		reserved[firstString(tool, "name")] = true
	}
	for _, tool := range nativeFacadeTools(r, compactFacadeTools(r, true)) {
		reserved[firstString(tool, "name")] = true
	}
	return reserved
}

// rootReservedURIs are the Hub's own views.
func rootReservedURIs(*Server, *http.Request) map[string]bool {
	return map[string]bool{"ui://widget/admin-v3.html": true}
}

// appMountChildren reads the caller-scoped child schema cache. Cold entries
// get a bounded refresh and a short wait, like the search catalog.
func (s *Server) appMountChildren(r *http.Request, refresh bool) ([]childAppTools, map[string]Agent) {
	profile, bound := AccessProfileFromRequest(r)
	if !bound || profile.RootTools == nil || len(*profile.RootTools) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	visible := s.publicAgentsLocked(r)
	s.mu.Unlock()
	agents := map[string]Agent{}
	children := []Agent{}
	for _, child := range visible {
		if !isChildMCPAgent(child) || isLogicalBrowserAgent(child) || childSearchUnreachable(child) {
			continue
		}
		if !profileAllowsTarget(r, child.AgentID) || !agentOwnerConnectionAllowed(r, child) {
			continue
		}
		agents[child.AgentID] = child
		children = append(children, child)
	}
	cache := s.childSearchCache()
	var waits []<-chan struct{}
	for _, child := range children {
		if !refresh {
			break
		}
		key, fingerprint := childSearchCacheKey(r, child), childSearchFingerprint(s, child)
		cache.mu.Lock()
		entry := cache.entries[key]
		fresh := childSearchEntryFresh(entry, fingerprint) && !s.childSearchGenerationChanged(entry, child)
		cache.mu.Unlock()
		if !fresh && len(waits) < childSearchColdLimit {
			if done := cache.startChildSearchRefresh(s, r, child, key, fingerprint); done != nil {
				waits = append(waits, done)
			}
		}
	}
	if len(waits) > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), childSearchRefreshWait)
		for _, done := range waits {
			select {
			case <-done:
			case <-ctx.Done():
			}
		}
		cancel()
	}
	out := []childAppTools{}
	for _, child := range children {
		key, fingerprint := childSearchCacheKey(r, child), childSearchFingerprint(s, child)
		cache.mu.Lock()
		entry := cache.entries[key]
		var tools []map[string]any
		if entry != nil && entry.fingerprint == fingerprint && !entry.loadedAt.IsZero() {
			tools = cloneChildSearchTools(entry.tools)
		}
		cache.mu.Unlock()
		allowed := make([]map[string]any, 0, len(tools))
		for _, tool := range tools {
			name := firstString(tool, "name")
			if rootToolSelected(profile, child.AgentID, name) && authorizeToolCall(r, child.AgentID, name) == nil {
				allowed = append(allowed, tool)
			}
		}
		if len(allowed) > 0 {
			out = append(out, childAppTools{ID: child.AgentID, Tools: allowed})
		}
	}
	return out, agents
}

func (s *Server) appMountsForRequest(r *http.Request, refresh bool) (appMountPlan, map[string]Agent) {
	children, agents := s.appMountChildren(r, refresh)
	return planAppMounts(children, rootReservedNames(r), rootReservedURIs(s, r)), agents
}

func (s *Server) rootMCPTools(r *http.Request, mounts appMountPlan, full bool) []map[string]any {
	facade := nativeFacadeTools(r, compactFacadeTools(r, full))
	if bezhookEnabled(s.cfg.BezHookEnabled) && s.requestHasAdminRole(r) && authorizeFacadeCall(r, exposeToolName, nil) == nil {
		facade = append(facade, nativeWriteTool(exposeToolDefinition()))
	}
	generic, _ := s.genericRootToolsForRequest(r, mounts)
	if full {
		facade = effectschema.WithEffects("hub", facade)
		mounts.Tools = effectschema.WithEffects("child", mounts.Tools)
		generic.Tools = effectschema.WithEffects("child", generic.Tools)
	}
	return presentConnectionTools(append(append(facade, mounts.Tools...), generic.Tools...), s.connectionToolList(r))
}

func (s *Server) rootMCPResources(r *http.Request, mounts appMountPlan) map[string]any {
	listed := s.appsSDKResourcesListForRequest(r)
	listed["resources"] = append(searchChildToolMaps(listed["resources"]), appMountResources(mounts)...)
	return listed
}

func (s *Server) rootToolTarget(r *http.Request, name string) (Agent, string, bool) {
	if name == "" || rootReservedNames(r)[name] {
		return Agent{}, "", false
	}
	plan, agents := s.appMountsForRequest(r, true)
	if child, ok := agents[plan.ToolChild[name]]; ok {
		return child, name, true
	}
	if !strings.HasPrefix(name, "root_") {
		return Agent{}, "", false
	}
	generic, agents := s.genericRootToolsForRequest(r, plan)
	selected := generic.ToolTargets[name]
	agent, ok := agents[selected.Target]
	return agent, selected.Tool, ok
}

// rootAppResourceTarget resolves a root resources/read URI to its mounted child.
func (s *Server) rootAppResourceTarget(r *http.Request, uri string) (Agent, bool) {
	if !strings.HasPrefix(uri, "ui://") || rootReservedURIs(s, r)[uri] {
		return Agent{}, false
	}
	plan, agents := s.appMountsForRequest(r, true)
	child, ok := agents[plan.URIChild[uri]]
	return child, ok
}
