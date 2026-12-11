package hub

import (
	"path/filepath"
	"testing"
)

func TestPublicAppBindingSurvivesLivenessAndMissingTarget(t *testing.T) {
	s := createChildSlugTestServer("node-44", "node-100")
	s.settings.Values["public_app_bindings"] = map[string]any{"agentbrowser": "mcp:shell:node-100:AgentBrowser"}
	s.agents["shell:node-100"].Status = "stale"
	s.mu.Lock()
	agents := s.publicAgentsLocked(nil)
	s.mu.Unlock()
	bound, found := findAgentForReconcile(agents, "mcp:shell:node-100:AgentBrowser")
	if !found || exposedAgentSlug(bound) != "agentbrowser" {
		t.Fatalf("bound child did not retain public slug")
	}
	got, ok := s.resolveExposedAgent("agentbrowser")
	if !ok || got.AgentID != "mcp:shell:node-100:AgentBrowser" {
		t.Fatalf("bound route moved to %q found=%v", got.AgentID, ok)
	}
	s.agents["shell:node-100"].Status = "disabled"
	children := s.agents["shell:node-100"].Meta["mcp_agents"].([]any)
	children[0].(map[string]any)["health"] = map[string]any{"protocol": map[string]any{"state": "failed"}}
	if got, ok = s.resolveExposedAgent("agentbrowser"); ok {
		t.Fatalf("disabled bound target fell through to %q", got.AgentID)
	}
	delete(s.agents, "shell:node-100")
	if got, ok = s.resolveExposedAgent("agentbrowser"); ok {
		t.Fatalf("missing bound target fell through to %q", got.AgentID)
	}
}

func TestPublicAppBindingCASAndPersistence(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{CtlToken: "ctl", ConfigDir: dir, RegistryStateFile: filepath.Join(dir, "registry_state.json")}
	s := New(cfg)
	t.Cleanup(func() { _ = s.Close() })
	initial, status := s.callHubTool("settings_get", nil)
	if status != 200 {
		t.Fatalf("get status %d", status)
	}
	revision := initial["revision"]
	value := map[string]any{"agentbrowser": "mcp:shell:node-100:AgentBrowser"}
	set := map[string]any{"settings": map[string]any{"public_app_bindings": value}}
	if _, status = s.callHubTool("settings_set", set); status != 409 {
		t.Fatalf("missing CAS status %d", status)
	}
	set["expected_revision"] = revision
	if _, status = s.callHubTool("settings_set", set); status != 200 {
		t.Fatalf("set status %d", status)
	}
	if _, status = s.callHubTool("settings_rollback", map[string]any{"revision": revision}); status != 409 {
		t.Fatalf("rollback without CAS status %d", status)
	}
	if _, status = s.callHubTool("settings_set", set); status != 409 {
		t.Fatalf("stale CAS status %d", status)
	}
	set["expected_revision"] = float64(1.5)
	if _, status = s.callHubTool("settings_set", set); status != 409 {
		t.Fatalf("fractional CAS status %d", status)
	}
	reloaded := New(cfg)
	defer reloaded.Close()
	got, status := reloaded.callHubTool("settings_get", nil)
	if status != 200 || mapValue(mapValue(got["settings"])["public_app_bindings"])["agentbrowser"] != value["agentbrowser"] {
		t.Fatalf("binding did not survive reload: status %d", status)
	}
}

func TestPublicAppBindingRejectsInvalidInput(t *testing.T) {
	for _, value := range []any{
		"not a map", map[string]any{"Bad Slug": "mcp:shell:node-100:AgentBrowser"},
		map[string]any{"agentbrowser": "shell:node-100"}, map[string]any{"agentbrowser": 12},
	} {
		if _, err := validateHubSettingValue("public_app_bindings", value); err == nil {
			t.Fatalf("accepted invalid binding %#v", value)
		}
	}
}

func TestPublicAppBindingFailedPersistenceDoesNotChangeRoute(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{CtlToken: "ctl", ConfigDir: dir, RegistryStateFile: dir})
	defer s.Close()
	before := s.settingsRevision
	_, status := s.callHubTool("settings_set", map[string]any{
		"settings":          map[string]any{"public_app_bindings": map[string]any{"app": "mcp:shell:node-100:app"}},
		"expected_revision": before,
	})
	if status != 500 || len(mapValue(s.settings.Values["public_app_bindings"])) != 0 || s.settingsRevision != before {
		t.Fatalf("failed persistence changed binding or revision: status=%d", status)
	}
}

func TestPublicAppBindingRollbackBeforeSettingExistedPreservesBinding(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{CtlToken: "ctl", ConfigDir: dir, RegistryStateFile: filepath.Join(dir, "registry_state.json")})
	defer s.Close()
	// A persisted revision from an older binary has no binding key.
	s.settingsHistory = []settingsRevision{{Revision: 1, Values: map[string]any{"stale_mcp_retention_days": 45}}}
	s.settingsRevision = 1
	target := "mcp:shell:node-100:AgentBrowser"
	_, status := s.callHubTool("settings_set", map[string]any{
		"settings":          map[string]any{"public_app_bindings": map[string]any{"agentbrowser": target}},
		"expected_revision": int64(1),
	})
	if status != 200 {
		t.Fatalf("binding setup status=%d", status)
	}
	_, status = s.callHubTool("settings_rollback", map[string]any{"revision": int64(1)})
	if status != 200 {
		t.Fatalf("legacy rollback status=%d", status)
	}
	settings, status := s.callHubTool("settings_get", nil)
	if status != 200 || mapValue(mapValue(settings["settings"])["public_app_bindings"])["agentbrowser"] != target {
		t.Fatal("legacy rollback removed or moved the binding")
	}
}

func TestPublicAppBindingCannotOverrideCanonicalRoutes(t *testing.T) {
	s := createChildSlugTestServer("node-44", "node-100")
	s.agents["shell:node-100"].Meta["file_transfer_version"] = 1
	other := "mcp:shell:node-44:AgentBrowser"
	for _, tc := range []struct{ slug, want string }{
		{"shell-node-100-agentbrowser", "mcp:shell:node-100:AgentBrowser"},
		{"mcp-shell-node-100-agentbrowser", "mcp:shell:node-100:AgentBrowser"},
		{"shell-node-100", "shell:node-100"},
		{"file-node-100", "file:node-100"},
	} {
		s.settings.Values["public_app_bindings"] = map[string]any{tc.slug: other}
		s.mu.Lock()
		agents := s.publicAgentsLocked(nil)
		s.mu.Unlock()
		seen := map[string]bool{}
		for _, agent := range agents {
			slug := exposedAgentSlug(agent)
			if seen[slug] {
				t.Errorf("duplicate advertised slug %q", slug)
			}
			seen[slug] = true
		}
		got, ok := s.resolveExposedAgent(tc.slug)
		if !ok || got.AgentID != tc.want {
			t.Errorf("canonical %q routed to %q found=%v", tc.slug, got.AgentID, ok)
		}
	}
}
func TestPublicAppBindingRejectsCanonicalCollisionOnSet(t *testing.T) {
	s := createChildSlugTestServer("node-44", "node-100")
	s.agents["shell:node-100"].Meta["file_transfer_version"] = 1
	for _, slug := range []string{"shell-node-100-agentbrowser", "mcp-shell-node-100-agentbrowser", "shell-node-100", "file-node-100"} {
		_, status := s.callHubTool("settings_set", map[string]any{
			"settings":          map[string]any{"public_app_bindings": map[string]any{slug: "mcp:shell:node-44:AgentBrowser"}},
			"expected_revision": s.settingsRevision,
		})
		if status != 400 {
			t.Errorf("collision %q accepted with status %d", slug, status)
		}
	}
}

func TestPublicAppBindingSchemaAvoidsGenericEditor(t *testing.T) {
	def, ok := hubSettingDefinitionFor("public_app_bindings")
	if !ok || !def.ReadOnly || !def.Advanced {
		t.Fatal("object binding must not be edited by generic scalar settings form")
	}
}

func TestPublicAppBindingNewCanonicalTargetTakesPrecedence(t *testing.T) {
	s := createChildSlugTestServer("node-44")
	alias := compactSlug("shell:node-100:AgentBrowser")
	_, status := s.callHubTool("settings_set", map[string]any{
		"settings":          map[string]any{"public_app_bindings": map[string]any{alias: "mcp:shell:node-44:AgentBrowser"}},
		"expected_revision": s.settingsRevision,
	})
	if status != 200 {
		t.Fatalf("initial binding status=%d", status)
	}
	added := createChildSlugTestServer("node-100")
	s.agents["shell:node-100"] = added.agents["shell:node-100"]
	defer added.Close()
	got, ok := s.resolveExposedAgent(alias)
	if !ok || got.AgentID != "mcp:shell:node-100:AgentBrowser" {
		t.Fatalf("new canonical target lost to old alias: got=%q found=%v", got.AgentID, ok)
	}
}
