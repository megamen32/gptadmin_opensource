package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExtractMCPManageAgentsFromStructuredResult(t *testing.T) {
	raw := map[string]any{
		"server_id": "control:node-a",
		"status":    "completed",
		"response": map[string]any{
			"structuredContent": map[string]any{
				"result": map[string]any{
					"structuredContent": map[string]any{
						"agents": []any{map[string]any{"ref": "filesystem", "enabled": true}},
					},
				},
			},
		},
	}
	rows, err := extractMCPManageAgents(raw)
	if err != nil || len(rows) != 1 || firstString(rows[0], "ref") != "filesystem" {
		t.Fatalf("extractMCPManageAgents() = %#v, %v", rows, err)
	}
}

func TestExtractMCPManageOAuthFromStructuredResult(t *testing.T) {
	raw := map[string]any{
		"status": "completed",
		"response": map[string]any{
			"structuredContent": map[string]any{
				"oauth": map[string]any{
					"authorization_url": "https://issuer.example/authorize?state=opaque",
					"state":             "opaque",
				},
			},
		},
	}
	got, err := extractMCPManageOAuth(raw)
	if err != nil || firstString(got, "authorization_url") == "" || firstString(got, "state") != "opaque" {
		t.Fatalf("extractMCPManageOAuth() = %#v, %v", got, err)
	}
}

func TestExtractMCPManageAgentsFromJSONTextAndConfirmedEmpty(t *testing.T) {
	textResult := map[string]any{"response": map[string]any{"content": []any{
		map[string]any{"type": "text", "text": `{"agents":[{"ref":"remote","enabled":false}]}`},
	}}}
	rows, err := extractMCPManageAgents(textResult)
	if err != nil || len(rows) != 1 || firstString(rows[0], "ref") != "remote" {
		t.Fatalf("JSON text extract = %#v, %v", rows, err)
	}

	empty, err := extractMCPManageAgents(map[string]any{"structuredContent": map[string]any{"agents": []any{}}})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("confirmed empty list = %#v, %v", empty, err)
	}
}

func TestExtractMCPManageAgentsFailsClosedOnMissingOrMalformedList(t *testing.T) {
	for name, raw := range map[string]map[string]any{
		"missing":   {"status": "completed", "response": map[string]any{"content": []any{map[string]any{"type": "text", "text": "MCP supervisors"}}}},
		"malformed": {"structuredContent": map[string]any{"agents": "not-an-array"}},
		"error":     {"isError": true, "content": []any{map[string]any{"type": "text", "text": "node offline"}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := extractMCPManageAgents(raw); err == nil {
				t.Fatalf("expected %s result to be unavailable", name)
			}
		})
	}
}

func TestNormalizeNodeMCPInventorySeparatesDesiredAndObservedStatus(t *testing.T) {
	rows, err := normalizeNodeMCPInventory("shell:node-a", []map[string]any{
		{"ref": "lazy", "name": "Lazy child", "enabled": true, "health": map[string]any{"protocol": map[string]any{"state": "unknown"}}},
		{"ref": "off", "enabled": false},
		{"ref": "bad", "enabled": true, "health": map[string]any{"process": map[string]any{"state": "exited"}}},
		{"ref": "running", "enabled": true, "health": map[string]any{"process": map[string]any{"state": "running"}}},
	})
	if err != nil || len(rows) != 4 {
		t.Fatalf("normalizeNodeMCPInventory() = %#v, %v", rows, err)
	}
	byRef := map[string]string{}
	for _, row := range rows {
		byRef[firstString(row, "ref")] = firstString(row, "status")
	}
	if byRef["lazy"] != "configured" || byRef["off"] != "disabled" || byRef["bad"] != "failed" || byRef["running"] != "online" {
		t.Fatalf("node status projection lost desired/observed distinction: %#v", byRef)
	}
}

func TestAdminHubMCPInventorySeparatesRegistryCategories(t *testing.T) {
	s := &Server{
		agents: map[string]*Agent{
			"shell:node-a": {
				AgentID: "shell:node-a", Name: "Node A", Kind: "virtual_shell", Status: "online",
				Meta: map[string]any{"mcp_agents": []any{
					map[string]any{"ref": "active", "name": "Active child", "enabled": true, "transport": "stdio"},
					map[string]any{"ref": "disabled", "name": "Disabled child", "enabled": false},
				}},
			},
			"file:node-a":    {AgentID: "file:node-a", Kind: "virtual_file", Meta: map[string]any{"backing_server_id": "shell:node-a"}},
			"control:node-a": {AgentID: "control:node-a", Kind: "virtual_control", Meta: map[string]any{"backing_server_id": "shell:node-a"}},
		},
		virtualMCP: map[string]bool{"network-proxy": true},
	}
	rows := s.adminHubMCPInventoryLocked(nil)
	seen := map[string]string{}
	for _, row := range rows {
		seen[firstString(row, "server_id")] = firstString(row, "registry_category")
	}
	if seen["hub"] != adminMCPInventoryHubCore || seen["network-proxy"] != adminMCPInventoryVirtual || seen["webhooks"] != adminMCPInventoryVirtual || seen["shell:node-a"] != adminMCPInventoryHost || seen["mcp:shell:node-a:active"] != adminMCPInventoryChild {
		t.Fatalf("missing or miscategorized Hub inventory rows: %#v", seen)
	}
	if _, exists := seen["control:node-a"]; exists {
		t.Fatalf("paired control target appeared as an installed server: %#v", seen)
	}
	if _, exists := seen["file:node-a"]; exists {
		t.Fatalf("paired file target appeared as an installed server: %#v", seen)
	}
	if len(rows) == 0 || strings.TrimSpace(firstString(rows[0], "registry_category")) == "" {
		t.Fatalf("inventory did not include category labels: %#v", rows)
	}
}

func TestAdminMCPManageRouterReturnsHubRegistryUnderAdminSession(t *testing.T) {
	adminPassword := "router-test-admin-password"
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: adminPassword})
	s.mu.Lock()
	s.virtualMCP["network-proxy"] = true
	s.virtualMCP["webhooks"] = false
	s.agents["shell:fixture-node"] = &Agent{
		AgentID: "shell:fixture-node", Name: "Fixture node", Kind: "virtual_shell", Status: "online",
		Meta: map[string]any{"mcp_agents": []any{map[string]any{
			"ref": "filesystem", "name": "Filesystem", "enabled": true, "transport": "stdio",
		}}},
	}
	s.mu.Unlock()
	handler := s.Handler()

	body := `{"target":"hub","action":"list"}`
	unauthenticated := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/manage", strings.NewReader(body))
	unauthenticated.Header.Set("Content-Type", "application/json")
	unauthenticatedResponse := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticatedResponse, unauthenticated)
	if unauthenticatedResponse.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list status=%d body=%s", unauthenticatedResponse.Code, unauthenticatedResponse.Body.String())
	}

	login := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader("password="+adminPassword+"&next=%2Fadmin%2F"))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginResponse := httptest.NewRecorder()
	handler.ServeHTTP(loginResponse, login)
	if loginResponse.Code != http.StatusFound {
		t.Fatalf("admin login status=%d body=%s", loginResponse.Code, loginResponse.Body.String())
	}
	var adminCookie *http.Cookie
	for _, cookie := range loginResponse.Result().Cookies() {
		if cookie.Name == adminSessionCookieName {
			adminCookie = cookie
			break
		}
	}
	if adminCookie == nil || adminCookie.Value == "" {
		t.Fatal("admin login did not issue a session cookie")
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/manage", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(adminCookie)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("authenticated Hub list status=%d body=%s", response.Code, response.Body.String())
	}
	var result struct {
		OK       bool   `json:"ok"`
		Target   string `json:"target"`
		Response struct {
			Complete bool             `json:"complete"`
			Servers  []map[string]any `json:"servers"`
		} `json:"response"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode Hub list response: %v; body=%s", err, response.Body.String())
	}
	if !result.OK || result.Target != "hub" || !result.Response.Complete {
		t.Fatalf("Hub list envelope = %#v", result)
	}
	byID := make(map[string]map[string]any, len(result.Response.Servers))
	for _, server := range result.Response.Servers {
		id, _ := server["server_id"].(string)
		byID[id] = server
	}
	for id, category := range map[string]string{
		"hub":                               adminMCPInventoryHubCore,
		"network-proxy":                     adminMCPInventoryVirtual,
		"webhooks":                          adminMCPInventoryVirtual,
		"shell:fixture-node":                adminMCPInventoryHost,
		"mcp:shell:fixture-node:filesystem": adminMCPInventoryChild,
	} {
		server := byID[id]
		if server == nil || server["registry_category"] != category {
			t.Errorf("registry row %q = %#v, want category %q; full registry=%#v", id, server, category, byID)
		}
	}
	if _, present := byID["control:fixture-node"]; present {
		t.Fatalf("paired control surface was listed as an installed MCP: %#v", byID["control:fixture-node"])
	}
	if _, present := byID["file:fixture-node"]; present {
		t.Fatalf("paired file surface was listed as an installed MCP: %#v", byID["file:fixture-node"])
	}
}

func TestNodeMCPConfiguredStatusAuthorizationRequired(t *testing.T) {
	item := map[string]any{"health": map[string]any{"protocol": map[string]any{"state": "auth_required"}, "process": map[string]any{"state": "remote"}}}
	if got := nodeMCPConfiguredStatus(item, true); got != "auth_required" {
		t.Fatalf("status=%s", got)
	}
	if got := nodeMCPConfiguredStatus(item, false); got != "disabled" {
		t.Fatalf("status=%s", got)
	}
}

func TestAdminMCPAttachRejectsUnknownMachine(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: "fixture-admin"})
	handler := s.Handler()
	login := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader("password=fixture-admin&next=%2Fadmin%2F"))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	session := httptest.NewRecorder()
	handler.ServeHTTP(session, login)
	if session.Code != http.StatusFound || len(session.Result().Cookies()) == 0 {
		t.Fatalf("login failed: %d", session.Code)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/manage", strings.NewReader(`{"action":"upsert","target":"shell:unknown","ref":"fixture","url":"https://example.test/mcp","auth":"none"}`))
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(session.Result().Cookies()[0])
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown machine: status=%d body=%s", response.Code, response.Body)
	}
}

func TestAdminMCPAttachAuthorizationAndValidationDoNotQueue(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "fixture-control"})
	t.Cleanup(func() { _ = s.Close() })
	s.mu.Lock()
	for _, entry := range []struct {
		name, status string
		approved     bool
	}{
		{"online", "online", true}, {"offline", "stale", true}, {"pending", "awaiting_approval", false},
	} {
		id := "shell:" + entry.name
		s.agents[id] = &Agent{AgentID: id, Name: entry.name, Kind: "virtual_shell", Status: entry.status, LastSeen: nowFloat(), Meta: map[string]any{"approved": entry.approved}}
	}
	s.mu.Unlock()
	handler := s.Handler()
	call := func(t *testing.T, body string, want int, auth bool) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/manage", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if auth {
			request.Header.Set("Authorization", "Bearer fixture-control")
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("got HTTP %d want %d: %s", response.Code, want, response.Body)
		}
		if strings.Contains(response.Body.String(), "never-return-7720") {
			t.Fatal("response contained submitted secret")
		}
		return response
	}
	prefix := `{"action":"upsert","target":"shell:online","ref":"fixture","url":"https://mcp.example.test/mcp"`
	call(t, prefix+`}`, http.StatusUnauthorized, false)
	call(t, strings.Replace(prefix, "shell:online", "shell:pending", 1)+`}`, http.StatusForbidden, true)
	call(t, strings.Replace(prefix, "shell:online", "shell:offline", 1)+`}`, http.StatusConflict, true)
	for name, suffix := range map[string]string{
		"conflicting Authorization": `,"auth":"bearer","bearer":"never-return-7720","headers":[{"name":"aUtHoRiZaTiOn","value":"never-return-7720"}]}`,
		"duplicate Authorization":   `,"headers":[{"name":"authorization","value":"never-return-7720"},{"name":"Authorization","value":"two"}]}`,
		"CRLF":                      `,"headers":[{"name":"X-Client","value":"never-return-7720\r\nX-Evil: foo"}]}`,
		"invalid name":              `,"headers":[{"name":"X Client","value":"a"}]}`,
		"reserved header":           `,"headers":[{"name":"mcp-session-id","value":"a"}]}`,
		"reserved configuration":    `,"owner_profile_id":"xyz"}`,
		"exclusive source":          `,"command":"echo"}`,
		"invalid transport":         `,"transport":"stdio"}`,
		"oversized header value":    `,"headers":[{"name":"X-Client","value":"` + strings.Repeat("a", 2049) + `"}]}`,
		"too many headers":          `,"headers":[` + strings.Repeat(`{"name":"X-Client","value":"a"},`, 12) + `{"name":"X-Last","value":"x"}]}`,
	} {
		t.Run(name, func(t *testing.T) { call(t, prefix+suffix, http.StatusBadRequest, true) })
	}
	for name, body := range map[string]string{
		"public bearer": strings.Replace(prefix, "https:", "http:", 1) + `,"auth":"bearer","bearer":"never-return-7720"}`,
		"scheme":        strings.Replace(prefix, "https:", "file:", 1) + `}`,
		"ref":           strings.Replace(prefix, `"fixture"`, `"../fixture"`, 1) + `}`,
		"URL length":    strings.Replace(prefix, "/mcp", "/"+strings.Repeat("a", 2048), 1) + `}`,
		"command NUL":   `{"action":"upsert","target":"shell:online","ref":"fixture","command":"exec\u0000"}`,
		"argv length":   `{"action":"upsert","target":"shell:online","ref":"fixture","command":"exec","args":["` + strings.Repeat("a", 2049) + `"]}`,
		"stdio auth":    `{"action":"upsert","target":"shell:online","ref":"fixture","command":"exec","auth":"oauth"}`,
	} {
		t.Run(name, func(t *testing.T) { call(t, body, http.StatusBadRequest, true) })
	}
	response := call(t, `{"action":"attach_targets"}`, http.StatusOK, true)
	if strings.Contains(response.Body.String(), "shell:pending") || !strings.Contains(response.Body.String(), `"reachable":false`) || !strings.Contains(response.Body.String(), `"reachable":true`) {
		t.Fatalf("incorrect picker inventory: %s", response.Body)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.shellJobs) != 0 {
		t.Fatal("a rejected attachment queued work")
	}
}
