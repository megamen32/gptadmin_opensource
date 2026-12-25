package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The owner may turn expose_service off for one connection. The tool then
// disappears from every catalog of that connection and refuses direct calls,
// while other connections keep it.

func toolSwitchHub(t *testing.T, connections ...string) (*Server, Config) {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{CtlToken: "ctl", ConfigDir: dir, RegistryStateFile: filepath.Join(dir, "registry_state.json"),
		OAuthClientSecret: "test-key", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"}
	s := New(cfg)
	t.Cleanup(func() { _ = s.Close() })
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range connections {
		s.oauthClients[id] = oauthClientMetadata{Role: "owner", CreatedAt: time.Now().Unix()}
	}
	if err := s.saveOAuthClientsStateLocked(); err != nil {
		t.Fatal(err)
	}
	return s, cfg
}

func toolSwitchRPC(t *testing.T, s *Server, token, method string, params map[string]any) string {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(payload)))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w.Body.String()
}

func toolSwitchToken(t *testing.T, s *Server, connection string) string {
	t.Helper()
	now := time.Now()
	token, err := s.signJWT(map[string]any{"sub": "admin", "client_id": connection, "scope": "gptadmin.read gptadmin.exec", "aud": "https://hub.example", "resource": "https://hub.example", "iss": "https://hub.example", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "kid": defaultJWTKeyID})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func toolSwitchCall(t *testing.T, s *Server, token, tool string, args map[string]any) string {
	t.Helper()
	return toolSwitchRPC(t, s, token, "tools/call", map[string]any{"name": tool, "arguments": args})
}

func setToolSwitch(t *testing.T, s *Server, token, id string, enabled bool) string {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"action": "set_tool", "id": id, "tool": exposeToolName, "enabled": enabled})
	return toolSwitchCall(t, s, token, "exec", map[string]any{"code": "return await mcp.call('hub','access_clients'," + string(args) + ")"})
}

// exposeSurfaces names every place where the connection still meets the tool.
func exposeSurfaces(t *testing.T, s *Server, token string) []string {
	t.Helper()
	found := []string{}
	see := func(surface string, present bool) {
		if present {
			found = append(found, surface)
		}
	}
	see("tools/list", strings.Contains(toolSwitchRPC(t, s, token, "tools/list", map[string]any{}), `"name":"expose_service"`))
	see("schema", strings.Contains(toolSwitchCall(t, s, token, "schema", map[string]any{"target": "hub"}), "expose_service"))
	see("schema of the tool", strings.Contains(toolSwitchCall(t, s, token, "schema", map[string]any{"target": "hub", "tool": exposeToolName}), "ttl_seconds"))
	see("search", strings.Contains(toolSwitchCall(t, s, token, "search", map[string]any{"query": "public HTTPS URL for a service", "target": "hub", "limit": 20}), "expose_service"))
	see("discover", strings.Contains(toolSwitchCall(t, s, token, "discover", map[string]any{"query": "expose service", "detail": "full"}), "expose_service"))
	see("Code Mode search", strings.Contains(toolSwitchCall(t, s, token, "exec", map[string]any{"code": "return (await mcp.search({query:'public HTTPS URL for a service',target:'hub',limit:20})).items.map(v => v.tool || v.name)"}), "expose_service"))
	see("Code Mode call", strings.Contains(toolSwitchCall(t, s, token, "exec", map[string]any{"code": "return Object.keys(await mcp.call('hub','expose_service',{action:'list'}))"}), "exposures"))
	see("direct call", strings.Contains(toolSwitchCall(t, s, token, exposeToolName, map[string]any{"action": "list"}), "exposures"))
	return found
}

var allExposeSurfaces = []string{"tools/list", "schema", "schema of the tool", "search", "discover", "Code Mode search", "Code Mode call", "direct call"}

func TestExposeServiceCanBeTurnedOffForOneConnection(t *testing.T) {
	s, cfg := toolSwitchHub(t, "chat-a", "chat-b")
	a, b := toolSwitchToken(t, s, "chat-a"), toolSwitchToken(t, s, "chat-b")
	for name, token := range map[string]string{"a": a, "b": b} {
		if got := exposeSurfaces(t, s, token); !slices.Equal(got, allExposeSurfaces) {
			t.Fatalf("%s must start with the tool on every surface: %v", name, got)
		}
	}

	if out := setToolSwitch(t, s, b, "chat-a", false); !strings.Contains(out, `disabled_tools`) {
		t.Fatalf("turn off: %s", out)
	}
	if got := exposeSurfaces(t, s, a); len(got) != 0 {
		t.Errorf("the tool is still reachable through %v", got)
	}
	if got := exposeSurfaces(t, s, b); !slices.Equal(got, allExposeSurfaces) {
		t.Errorf("the other connection lost the tool: %v", got)
	}
	// The refusal names the cause and the exact way back.
	refusal := toolSwitchCall(t, s, a, exposeToolName, map[string]any{"action": "create", "target": "n1", "port": 3000})
	for _, want := range []string{"turned off for this connection", "set_tool", "chat-a"} {
		if !strings.Contains(refusal, want) {
			t.Errorf("refusal misses %q: %s", want, refusal)
		}
	}
	// The other tools of the connection keep working and the list shows the switch.
	if out := toolSwitchCall(t, s, a, "exec", map[string]any{"code": "return (await mcp.call('hub','access_clients',{action:'list'})).clients.filter(v => (v.disabled_tools||[]).length).map(v => v.id)"}); !strings.Contains(out, "chat-a") || strings.Contains(out, "chat-b") {
		t.Errorf("inventory does not show the switch: %s", out)
	}

	restarted := New(cfg)
	defer restarted.Close()
	if got := exposeSurfaces(t, restarted, a); len(got) != 0 {
		t.Errorf("a restart turned the tool on: %v", got)
	}

	if out := setToolSwitch(t, s, b, "chat-a", true); strings.Contains(out, `"isError":true`) {
		t.Fatalf("turn on: %s", out)
	}
	if got := exposeSurfaces(t, s, a); !slices.Equal(got, allExposeSurfaces) {
		t.Errorf("turned on again, missing surfaces: %v", got)
	}
}

// Each sign-in of an app gets its own connection id, so a switch on the app's
// registration has to reach all of them.
func TestExposeServiceSwitchOnTheAppReachesEverySignIn(t *testing.T) {
	s, _ := toolSwitchHub(t, "app", "admin")
	s.mu.Lock()
	s.oauthClients[oauthBindingPrefix+"one"] = oauthClientMetadata{Role: "owner", CreatedAt: time.Now().Unix(), RegistrationID: "app"}
	err := s.saveOAuthClientsStateLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.issueOAuthConnectionToken(managedMCPToken{ClientID: "app", OAuthBindingID: oauthBindingPrefix + "one", Audience: "https://hub.example", Scope: "gptadmin.read gptadmin.exec"})
	if err != nil {
		t.Fatal(err)
	}
	if got := exposeSurfaces(t, s, token); !slices.Equal(got, allExposeSurfaces) {
		t.Fatalf("sign-in must start with the tool: %v", got)
	}
	setToolSwitch(t, s, toolSwitchToken(t, s, "admin"), "app", false)
	if got := exposeSurfaces(t, s, token); len(got) != 0 {
		t.Errorf("the tool is still reachable through %v", got)
	}
}

func TestExposeServiceSwitchCoversNamedTokenAndItsRotation(t *testing.T) {
	s, _ := toolSwitchHub(t, "admin")
	token, record, err := s.issueManagedMCPToken("named", 7, s.cfg.PublicOrigin, s.cfg.PublicOrigin)
	if err != nil {
		t.Fatal(err)
	}
	admin := toolSwitchToken(t, s, "admin")
	toolSwitchCall(t, s, admin, "exec", map[string]any{"code": "return await mcp.call('hub','access_clients',{action:'set_role',id:'" + record.ID + "',role:'owner'})"})
	if got := exposeSurfaces(t, s, token); !slices.Equal(got, allExposeSurfaces) {
		t.Fatalf("named token must start with the tool: %v", got)
	}
	setToolSwitch(t, s, admin, record.ID, false)
	if got := exposeSurfaces(t, s, token); len(got) != 0 {
		t.Errorf("the tool is still reachable through %v", got)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/tokens/"+record.ID+"/rotate", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	var rotated struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rotated); err != nil || rotated.AccessToken == "" {
		t.Fatalf("rotate status=%d", w.Code)
	}
	if got := exposeSurfaces(t, s, rotated.AccessToken); len(got) != 0 {
		t.Errorf("rotation turned the tool on: %v", got)
	}
}

func TestToolSwitchRejectsWhatItCannotDo(t *testing.T) {
	s, _ := toolSwitchHub(t, "admin")
	s.mu.Lock()
	s.oauthClients["plain"] = oauthClientMetadata{Role: "client", CreatedAt: time.Now().Unix()}
	s.managedMCP["refresh"] = managedMCPToken{ID: "refresh", ClientID: "admin", TokenKind: "oauth_refresh"}
	err := s.saveOAuthClientsStateLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	put := func(id, body string) int {
		req := httptest.NewRequest(http.MethodPut, "/admin/api/client-tools/"+id, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w.Code
	}
	for name, tc := range map[string]struct {
		id, body string
		want     int
	}{
		"unknown connection":  {"nobody", `{"tool":"expose_service","enabled":false}`, 404},
		"credential history":  {"refresh", `{"tool":"expose_service","enabled":false}`, 404},
		"tool without switch": {"admin", `{"tool":"exec","enabled":false}`, 400},
		"missing choice":      {"admin", `{"tool":"expose_service"}`, 400},
		"valid":               {"admin", `{"tool":"expose_service","enabled":false}`, 200},
		"repeat":              {"admin", `{"tool":"expose_service","enabled":false}`, 200},
	} {
		if got := put(tc.id, tc.body); got != tc.want {
			t.Errorf("%s: status %d, want %d", name, got, tc.want)
		}
	}
	if out := setToolSwitch(t, s, toolSwitchToken(t, s, "plain"), "admin", true); strings.Contains(out, `disabled_tools\":[]`) || exposeSurfaces(t, s, toolSwitchToken(t, s, "admin")) != nil && len(exposeSurfaces(t, s, toolSwitchToken(t, s, "admin"))) != 0 {
		t.Errorf("an ordinary client changed the switch: %s", out)
	}
}
