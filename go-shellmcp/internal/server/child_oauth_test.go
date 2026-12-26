package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
)

func TestChildOAuthAuthorizeCallbackRefreshAndDurableBearer(t *testing.T) {
	var mu sync.Mutex
	var clientID, codeChallenge, refreshToken string
	accessToken := "access-token-1"
	refreshCount := 0
	var issuer *httptest.Server
	var child *httptest.Server

	child = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q`, issuer.URL+"/.well-known/oauth-protected-resource"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		want := accessToken
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var request struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode child request: %v", err)
		}
		result := map[string]any{}
		switch request.Method {
		case "server/discover":
			w.WriteHeader(http.StatusBadRequest)
			return
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "mock-child"}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "mock_echo", "inputSchema": map[string]any{"type": "object"}}}}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		default:
			t.Fatalf("unexpected child method %q", request.Method)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))

	issuer = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			_ = json.NewEncoder(w).Encode(map[string]any{"resource": child.URL + "/mcp", "authorization_servers": []string{issuer.URL}, "scopes_supported": []string{"mcp.tools"}})
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": issuer.URL, "authorization_endpoint": issuer.URL + "/authorize", "token_endpoint": issuer.URL + "/token", "registration_endpoint": issuer.URL + "/register",
				"grant_types_supported": []string{"authorization_code", "refresh_token"}, "response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"},
			})
		case "/register":
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatalf("decode DCR: %v", err)
			}
			redirects, _ := request["redirect_uris"].([]any)
			if len(redirects) != 1 || request["token_endpoint_auth_method"] != "none" {
				t.Fatalf("invalid DCR request: %#v", request)
			}
			mu.Lock()
			clientID = "public-client-1"
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"client_id": clientID})
		case "/authorize":
			query := r.URL.Query()
			if query.Get("code_challenge_method") != "S256" || query.Get("client_id") != clientID || query.Get("scope") != "mcp.tools" {
				t.Fatalf("invalid authorization request: %s", r.URL.RawQuery)
			}
			mu.Lock()
			codeChallenge = query.Get("code_challenge")
			mu.Unlock()
			redirect, _ := url.Parse(query.Get("redirect_uri"))
			params := redirect.Query()
			params.Set("code", "authorization-code-1")
			params.Set("state", query.Get("state"))
			redirect.RawQuery = params.Encode()
			http.Redirect(w, r, redirect.String(), http.StatusFound)
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Fatalf("parse token form: %v", err)
			}
			grant := r.Form.Get("grant_type")
			mu.Lock()
			defer mu.Unlock()
			switch grant {
			case "authorization_code":
				verifier := r.Form.Get("code_verifier")
				digest := sha256.Sum256([]byte(verifier))
				if base64.RawURLEncoding.EncodeToString(digest[:]) != codeChallenge || r.Form.Get("code") != "authorization-code-1" {
					t.Fatalf("PKCE verifier was not bound to authorization code")
				}
				refreshToken = "refresh-token-1"
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": accessToken, "refresh_token": refreshToken, "token_type": "Bearer", "expires_in": 1, "refresh_token_expires_in": 600, "scope": "mcp.tools"})
			case "refresh_token":
				if r.Form.Get("refresh_token") != refreshToken {
					t.Fatalf("unexpected refresh token")
				}
				refreshCount++
				accessToken = "access-token-2"
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": accessToken, "token_type": "Bearer", "expires_in": 600, "scope": "mcp.tools"})
			default:
				t.Fatalf("unexpected grant %q", grant)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer child.Close()
	defer issuer.Close()
	oldDefaultTransport := http.DefaultTransport
	http.DefaultTransport = issuer.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = oldDefaultTransport })

	configPath := filepath.Join(t.TempDir(), "agents.json")
	s := New(Config{MCPConfig: configPath, BaseURL: "https://shell.example", SpillDir: t.TempDir()})
	defer s.Close()
	_, err := s.mcpManage(map[string]any{"action": "upsert", "config": map[string]any{
		"ref": "AirlockPersonal", "transport": "streamable-http", "url": child.URL + "/mcp", "enabled": true,
		"oauth": map[string]any{"enabled": true, "redirect_uri": "https://shell.example/mcp/oauth/callback"},
	}})
	if err != nil {
		t.Fatalf("upsert OAuth child: %v", err)
	}
	startedRaw, err := s.mcpChildCall(context.Background(), map[string]any{"ref": "AirlockPersonal", "name": "test", "arguments": map[string]any{}})
	if err != nil {
		t.Fatalf("missing actionable authorization result: %v", err)
	}
	structured := asMap(startedRaw["structuredContent"])
	authorizationURL := firstString(structured, "reauthorization_url")
	if startedRaw["isError"] != true || firstString(structured, "instruction") == "" {
		t.Fatal("missing authorization error or next action")
	}
	link, err := url.Parse(authorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	state := link.Query().Get("state")
	if authorizationURL == "" || state == "" || strings.Contains(authorizationURL, accessToken) {
		t.Fatal("unsafe/empty authorization result")
	}
	authorizationRequest, err := url.Parse(authorizationURL)
	if err != nil || authorizationRequest.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("authorization URL omitted PKCE S256: %s", authorizationURL)
	}
	wrong := httptest.NewRecorder()
	s.Handler().ServeHTTP(wrong, httptest.NewRequest(http.MethodGet, "/mcp/oauth/callback?state=wrong&code=authorization-code-1", nil))
	if wrong.Code != http.StatusBadRequest {
		t.Fatalf("wrong callback state status=%d body=%s", wrong.Code, wrong.Body.String())
	}
	authorizationClient := issuer.Client()
	authorizationClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	authorizationResponse, err := authorizationClient.Get(authorizationURL)
	if err != nil {
		t.Fatalf("authorization request: %v", err)
	}
	if authorizationResponse.StatusCode != http.StatusFound {
		authorizationResponse.Body.Close()
		t.Fatalf("authorization status=%d want %d", authorizationResponse.StatusCode, http.StatusFound)
	}
	location := authorizationResponse.Header.Get("Location")
	authorizationResponse.Body.Close()
	redirect, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse authorization redirect: %v", err)
	}
	redirectQuery := redirect.Query()
	if redirectQuery.Get("state") != state || redirectQuery.Get("code") == "" {
		t.Fatalf("authorization redirect lacks callback values: %s", location)
	}
	callback := httptest.NewRecorder()
	s.Handler().ServeHTTP(callback, httptest.NewRequest(http.MethodGet, "/mcp/oauth/callback?"+redirectQuery.Encode(), nil))
	if callback.Code != http.StatusOK || !strings.Contains(callback.Body.String(), "Authorization completed") {
		t.Fatalf("callback status=%d body=%s", callback.Code, callback.Body.String())
	}
	agent, err := s.supervisor.Agent("AirlockPersonal")
	if err != nil {
		t.Fatal(err)
	}
	tools, err := s.childMCP.ListTools(context.Background(), agent)
	if err != nil || len(tools) != 1 || tools[0]["name"] != "mock_echo" {
		t.Fatalf("authorized child tools/list failed: tools=%#v err=%v", tools, err)
	}
	statusRaw, err := s.mcpManage(map[string]any{"action": "oauth_state", "ref": "AirlockPersonal"})
	if err != nil || firstString(asMap(asMap(statusRaw["structuredContent"])["oauth"]), "state") != "authorized" {
		t.Fatalf("oauth state=%#v err=%v", statusRaw, err)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := New(Config{MCPConfig: configPath, BaseURL: "https://shell.example", SpillDir: t.TempDir()})
	defer restarted.Close()
	restartedAgent, err := restarted.supervisor.Agent("AirlockPersonal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.childMCP.ListTools(context.Background(), restartedAgent); err != nil {
		t.Fatalf("durable OAuth token was not refreshed/reused: %v", err)
	}
	mu.Lock()
	gotRefresh := refreshCount
	mu.Unlock()
	if gotRefresh == 0 {
		t.Fatal("expired access token did not use refresh_token")
	}
	storePath := filepath.Join(filepath.Dir(configPath), "mcp-oauth-state.json")
	if info, err := os.Stat(storePath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("OAuth store mode=%v err=%v want 0600", info.Mode().Perm(), err)
	}
	configBytes, _ := os.ReadFile(configPath)
	if strings.Contains(string(configBytes), accessToken) || strings.Contains(string(configBytes), refreshToken) {
		t.Fatal("OAuth token leaked into MCP registry")
	}
}

func TestChildOAuthMissingTokenIsAuthRequired(t *testing.T) {
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer child.Close()
	s := New(Config{MCPConfig: filepath.Join(t.TempDir(), "agents.json"), SpillDir: t.TempDir()})
	defer s.Close()
	_, err := s.mcpManage(map[string]any{"action": "upsert", "config": map[string]any{
		"ref": "AirlockDemo88", "transport": "streamable-http", "url": child.URL, "enabled": true,
		"oauth": map[string]any{"enabled": true, "redirect_uri": "https://shell.example/mcp/oauth/callback"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := s.supervisor.Agent("AirlockDemo88")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.childMCP.ListTools(context.Background(), agent); !mcpclient.IsAuthorizationRequired(err) || !strings.Contains(err.Error(), "auth_required") {
		t.Fatalf("missing OAuth token error=%v", err)
	}
}

func firstString(values map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := values[key].(string); ok {
			return value
		}
	}
	return ""
}

func asMap(value any) map[string]any {
	if values, ok := value.(map[string]any); ok {
		return values
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil
	}
	return values
}
