package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMemorySlotSettingsContract(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "fixture-control"})
	defer s.Close()
	for _, value := range []string{`{"defaults":{"memory":"GrepMesh"}}`, `{"defaults":{"memory":"other-memory"},"shell:fixture":{"memory":"inherit"}}`, `{"defaults":{"memory":"disabled"}}`} {
		req := httptest.NewRequest(http.MethodPut, "/admin/api/settings", strings.NewReader(`{"preferred_slots":`+value+`}`))
		req.Header.Set("Authorization", "Bearer fixture-control")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("settings %s: %d %s", value, w.Code, w.Body.String())
		}
	}
	for _, value := range []string{`"mcp:shell:other:secret"`, `"../../etc"`, `""`} {
		req := httptest.NewRequest(http.MethodPut, "/admin/api/settings", strings.NewReader(`{"preferred_slots":{"defaults":{"memory":`+value+`}}}`))
		req.Header.Set("Authorization", "Bearer fixture-control")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid provider %s accepted: %d", value, w.Code)
		}
	}
}

func TestMemorySlotRespectsConnectionPermissions(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	id := "shell:fixture"
	s.mu.Lock()
	s.agents[id] = &Agent{AgentID: id, Kind: "virtual_shell", Status: "online", Meta: map[string]any{"approved": true, "mcp_agents": []any{map[string]any{"ref": "GrepMesh", "enabled": true, "health": map[string]any{"protocol": map[string]any{"state": "ready", "tools_count": 1}}}}}}
	s.mu.Unlock()
	if _, status := s.callHubTool("settings_set", map[string]any{"settings": map[string]any{"preferred_slots": map[string]any{"defaults": map[string]any{"memory": "GrepMesh"}}}}); status != 200 {
		t.Fatal(status)
	}
	got := compactJSON(s.appsSDKCallForRequest(r, "discover", map[string]any{"query": "slots"}))
	if !strings.Contains(got, `"memory":{"next":`) || !strings.Contains(got, `"state":"not_probed"`) {
		t.Fatal(got)
	}
	denied := requestWithAccessProfile(r, AccessProfile{ID: "restricted", AccessMode: accessModeReadonly, AllowedTargets: []string{"hub", id}, AllowedTools: []string{"discover"}})
	got = compactJSON(s.appsSDKCallForRequest(denied, "discover", map[string]any{"query": "slots"}))
	if strings.Contains(got, "GrepMesh") || strings.Contains(got, "read_roots") {
		t.Fatal(got)
	}
}
