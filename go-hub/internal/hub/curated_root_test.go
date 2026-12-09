package hub

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCuratedRootCatalog(t *testing.T) {
	for _, mode := range []string{accessModeFull, accessModeReadonly} {
		r := requestWithAccessProfile(httptest.NewRequest("POST", "/mcp", nil), AccessProfile{AccessMode: mode, AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}})
		compact := nativeCatalogToolNames(compactFacadeTools(r, false))
		full := nativeCatalogToolNames(compactFacadeTools(r, true))
		if !reflect.DeepEqual(compact, full) {
			t.Errorf("%s detail differs: %v / %v", mode, compact, full)
		}
		names := catalogNamesSet(compactFacadeTools(r, false))
		for _, name := range []string{"discover", "search", "schema", "ro", "job", "expand"} {
			if !names[name] {
				t.Errorf("%s missing %s", mode, name)
			}
		}
		for _, name := range []string{"demo", "handover_start", "handover_status", "settings_get", "ui", "fleetExec"} {
			if names[name] {
				t.Errorf("%s advertises %s", mode, name)
			}
		}
		for _, name := range []string{"exec", "secret_request", "file_share", "fleet_transfer"} {
			if names[name] != (mode == accessModeFull) {
				t.Errorf("%s unexpected %s=%t", mode, name, names[name])
			}
		}
	}
}

func TestCuratedRootUsesStoredRoleForExposure(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), OAuthClientSecret: "test-key", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"})
	s.mu.Lock()
	for _, role := range []string{"client", "admin", "owner"} {
		s.oauthClients[role] = oauthClientMetadata{Role: role, CreatedAt: time.Now().Unix()}
	}
	err := s.saveOAuthClientsStateLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"client", "admin", "owner"} {
		token, err := s.signJWT(map[string]any{"sub": role, "client_id": role, "scope": "gptadmin.read gptadmin.exec", "aud": "https://hub.example", "resource": "https://hub.example", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "kid": defaultJWTKeyID})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, tool := range outputRows(mapValue(body["result"])["tools"]) {
			if firstString(mapValue(tool), "name") == exposeToolName {
				found = true
			}
		}
		if found != (role != "client") {
			t.Errorf("role %s exposed=%t", role, found)
		}
	}
}

func TestRetiredRootCallsExplainMigration(t *testing.T) {
	s := New(Config{})
	for _, name := range []string{"demo", "handover_start", "handover_status"} {
		result, _ := s.callHubToolForRequest(nil, name, nil)
		if result["status"] != "failed" || !strings.Contains(strings.ToLower(firstString(result, "error")), "use ") {
			t.Errorf("%s: %#v", name, result)
		}
	}
}

func TestRetiredRootNamesCannotBeMountedByChildren(t *testing.T) {
	reserved := rootReservedNames(httptest.NewRequest("POST", "/mcp", nil))
	for _, name := range []string{"demo", "handover_start", "handover_status"} {
		plan := planAppMounts([]childAppTools{{ID: "child", Tools: []map[string]any{appTool(name, uiMeta("ui://child/view"))}}}, reserved, nil)
		if len(plan.Tools) != 0 {
			t.Errorf("retired root name %q was advertised by a child", name)
		}
	}
}

func TestExposeRequiresStoredAdminRole(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	for _, role := range []string{"client", "admin", "owner"} {
		s.oauthClients[role] = oauthClientMetadata{Role: role}
		r := requestWithAuthClaims(httptest.NewRequest("POST", "/mcp", nil), map[string]any{"client_id": role, "scope": "gptadmin.read gptadmin.exec"})
		_, status := s.callHubToolForRequest(r, exposeToolName, map[string]any{"action": "list"})
		if (status == 200) != (role != "client") {
			t.Errorf("role %s got status %d", role, status)
		}
	}
}
