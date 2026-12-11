package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func createChildSlugTestServer(names ...string) *Server {
	server := New(Config{CtlToken: "ctl"})
	for _, name := range names {
		id := "shell:" + name
		server.agents[id] = &Agent{
			AgentID: id, Name: "Shell: " + name, Kind: "virtual_shell", Status: "online",
			Meta: map[string]any{"mcp_agents": []any{
				map[string]any{"ref": "AgentBrowser", "name": "Browser " + name, "enabled": true, "transport": "stdio"},
				map[string]any{"ref": "DisabledBrowser", "enabled": false, "transport": "stdio"},
			}},
		}
	}
	return server
}

func TestChildSlugQualifiedAliasPreservesUniqueLegacyURL(t *testing.T) {
	server := createChildSlugTestServer("mac-mini-2012.lan")
	for _, slug := range []string{"agentbrowser", "shell-mac-mini-2012-lan-agentbrowser"} {
		agent, ok := server.resolveExposedAgent(slug)
		if !ok || agent.AgentID != "mcp:shell:mac-mini-2012.lan:AgentBrowser" {
			t.Fatalf("slug %q resolves %q, found=%v", slug, agent.AgentID, ok)
		}
	}
	if _, ok := server.resolveExposedAgent("shell-mac-mini-2012-lan-disabledbrowser"); ok {
		t.Fatal("Disabled child is exposed")
	}
}

func TestChildSlugDuplicateReferencesPublishStableQualifiedURLs(t *testing.T) {
	server := createChildSlugTestServer("mac-mini-2012.lan", "node-44")
	expected := map[string]string{
		"mcp:shell:mac-mini-2012.lan:AgentBrowser": "shell-mac-mini-2012-lan-agentbrowser",
		"mcp:shell:node-44:AgentBrowser":         "shell-node-44-agentbrowser",
	}
	for attempt := 0; attempt < 64; attempt++ {
		server.mu.Lock()
		agents := server.publicAgentsLocked(nil)
		server.mu.Unlock()
		found := 0
		for _, agent := range agents {
			slug, ok := expected[agent.AgentID]
			if !ok {
				continue
			}
			found++
			if got := exposedAgentSlug(agent); got != slug {
				t.Fatalf("attempt %d: child %q slug=%q, want=%q", attempt, agent.AgentID, got, slug)
			}
			resolved, ok := server.resolveExposedAgent(slug)
			if !ok || resolved.AgentID != agent.AgentID {
				t.Fatalf("attempt %d: slug %q resolves %q, found=%v", attempt, slug, resolved.AgentID, ok)
			}
		}
		if found != len(expected) {
			t.Fatalf("Published children=%d, want=%d", found, len(expected))
		}
	}
	server.mu.Lock()
	delete(server.agents, "shell:node-44")
	server.mu.Unlock()
	agent, ok := server.resolveExposedAgent("shell-mac-mini-2012-lan-agentbrowser")
	if !ok || agent.AgentID != "mcp:shell:mac-mini-2012.lan:AgentBrowser" {
		t.Fatalf("Retained qualified URL resolves %q, found=%v", agent.AgentID, ok)
	}
}

func TestChildSlugQualifiedEndpointRequiresAuthentication(t *testing.T) {
	server := createChildSlugTestServer("mac-mini-2012.lan")
	request := httptest.NewRequest(http.MethodGet, "/server/shell-mac-mini-2012-lan-agentbrowser/card", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("Unauthenticated qualified endpoint status=%d, want=%d", response.Code, http.StatusUnauthorized)
	}
}

func TestFreshRouteOnlyChildOwnsBareSlugOverStaleLegacyChild(t *testing.T) {
	server := createChildSlugTestServer("mac-mini-2012.lan")
	server.mu.Lock()
	server.agents["shell:mac-mini-2012.lan"].Status = "stale"
	server.membershipRoutes["shell:mac-mini-node"] = nodePeerRoute{URL: "https://node.example", LocalID: "new-id", CatalogFresh: true}
	server.membershipRouteMeta["shell:mac-mini-node"] = map[string]any{
		"mcp_agents":                []any{map[string]any{"ref": "AgentBrowser", "name": "Browser mac-mini-node", "enabled": true, "transport": "streamable-http"}},
		"membership_catalog_status": "complete",
	}
	agents := server.publicAgentsLocked(nil)
	server.mu.Unlock()
	live, ok := findAgentForReconcile(agents, "mcp:shell:mac-mini-node:AgentBrowser")
	if !ok || exposedAgentSlug(live) != "shell-mac-mini-node-agentbrowser" {
		t.Fatalf("fresh route-only child lost qualified slug: %+v found=%v", live, ok)
	}
	stale, ok := findAgentForReconcile(agents, "mcp:shell:mac-mini-2012.lan:AgentBrowser")
	if !ok || exposedAgentSlug(stale) != "shell-mac-mini-2012-lan-agentbrowser" {
		t.Fatalf("stale child lost qualified diagnostic slug: %+v found=%v", stale, ok)
	}
	resolved, ok := server.resolveExposedAgent("agentbrowser")
	if !ok || resolved.AgentID != live.AgentID {
		t.Fatalf("bare slug resolves to stale child: %+v found=%v", resolved, ok)
	}
}

func TestUnboundChildAdvertisedEndpointStableAcrossDuplicateAndLiveness(t *testing.T) {
	server := createChildSlugTestServer("qa-alpha")
	defer server.Close()
	target := "mcp:shell:qa-alpha:AgentBrowser"
	expected := "shell-qa-alpha-agentbrowser"
	check := func(stage string) {
		server.mu.Lock()
		agents := server.publicAgentsLocked(nil)
		server.mu.Unlock()
		child, ok := findAgentForReconcile(agents, target)
		if !ok || exposedAgentSlug(child) != expected || firstString(child.Meta, "public_mcp_path") != "/server/"+expected+"/mcp" {
			t.Fatalf("%s: unstable advertised child: %+v found=%v", stage, child, ok)
		}
		if got, ok := server.resolveExposedAgent(expected); !ok || got.AgentID != target {
			t.Fatalf("%s: canonical route lost", stage)
		}
	}
	check("unique")
	second := createChildSlugTestServer("qa-bravo")
	defer second.Close()
	server.mu.Lock()
	server.agents["shell:qa-bravo"] = second.agents["shell:qa-bravo"]
	server.mu.Unlock()
	check("duplicate")
	server.mu.Lock()
	server.agents["shell:qa-alpha"].Status = "stale"
	server.mu.Unlock()
	check("offline")
	got, ok := server.resolveExposedAgent("agentbrowser")
	if !ok || got.AgentID != "mcp:shell:qa-bravo:AgentBrowser" {
		t.Fatalf("legacy bare route not retained: %+v %v", got, ok)
	}
}
