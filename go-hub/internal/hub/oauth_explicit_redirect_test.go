package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestExplicitOAuthRedirectAllowlistIsExactAndValidated(t *testing.T) {
	good := "https://legacy.example/oauth/callback?tenant=one"
	redirects := parseExplicitOAuthRedirects(`["https://legacy.example/oauth/callback?tenant=one"]`)
	s := New(Config{OAuthAllowedRedirects: redirects, PublicOrigin: "https://hub.example", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	if !s.allowedRedirect(good) {
		t.Fatal("explicit registered redirect rejected")
	}
	if !s.allowedRedirect("https://msg.bezrabotnyi.com/codex-mcp/callback/PzIDesaBjo8m") {
		t.Fatal("Codex MCP callback rejected")
	}
	for _, bad := range []string{"http://legacy.example/oauth/callback?tenant=two"} {
		if s.allowedRedirect(bad) {
			t.Fatalf("non-matching redirect accepted: %s", bad)
		}
	}
	for _, callback := range []string{"https://evil.example/oauth/callback?tenant=one", "https://new-client.example/any/path"} {
		if !s.allowedRedirect(callback) {
			t.Fatalf("HTTPS callback rejected: %s", callback)
		}
	}
	for _, raw := range []string{`["http://evil.example/cb"]`, `["https://user:pass@legacy.example/cb"]`, `["https://legacy.example/cb#fragment"]`, `["https://legacy.example/cb#"]`, `["https://legacy.example:99999/cb"]`, `["https://legacy.example/cb",`, `"https://legacy.example/cb"`} {
		if len(parseExplicitOAuthRedirects(raw)) != 0 {
			t.Fatal("invalid configuration must fail closed")
		}
	}
}

func TestExplicitOAuthRedirectKeepsClientBinding(t *testing.T) {
	good := "https://legacy.example/callback?tenant=one"
	other := "https://legacy.example/callback?tenant=two"
	s := New(Config{OAuthAllowedRedirects: []string{good, other}, PublicOrigin: "https://hub.example", MCPResource: "https://hub.example", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	register := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(`{"redirect_uris":["https://legacy.example/callback?tenant=one"]}`))
	register.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, register)
	if w.Code != http.StatusCreated {
		t.Fatalf("registration: %d", w.Code)
	}
	var client struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &client); err != nil || client.ClientID == "" {
		t.Fatal("registration did not produce client id")
	}
	for _, tc := range []struct {
		redirect string
		want     int
	}{{good, http.StatusOK}, {other, http.StatusBadRequest}} {
		q := url.Values{"response_type": {"code"}, "client_id": {client.ClientID}, "redirect_uri": {tc.redirect}, "resource": {"https://hub.example"}, "code_challenge": {"challenge"}, "code_challenge_method": {"S256"}}
		req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("authorize status %d, want %d", rec.Code, tc.want)
		}
	}
}

func TestRegisteredHTTPSOAuthRedirectDoesNotNeedGlobalAllowlist(t *testing.T) {
	callback := "https://new-client.example/codex/callback"
	s := New(Config{PublicOrigin: "https://hub.example", MCPResource: "https://hub.example", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	register := httptest.NewRequest(http.MethodPost, "/register", bytes.NewBufferString(`{"redirect_uris":["https://new-client.example/codex/callback"]}`))
	register.Header.Set("Content-Type", "application/json")
	registered := httptest.NewRecorder()
	s.Handler().ServeHTTP(registered, register)
	if registered.Code != http.StatusCreated {
		t.Fatalf("registration: %d", registered.Code)
	}
	var client struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(registered.Body.Bytes(), &client); err != nil || client.ClientID == "" {
		t.Fatal("registration did not produce client id")
	}
	q := url.Values{"response_type": {"code"}, "client_id": {client.ClientID}, "redirect_uri": {callback}, "resource": {"https://hub.example"}, "code_challenge": {"challenge"}, "code_challenge_method": {"S256"}}
	req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authorize status %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
}

func TestOAuthTokenAcceptsHTTPSCallbackVariant(t *testing.T) {
	if !oauthRedirectMatches("https://chatgpt.com/connector/oauth/first", "https://chatgpt.com/connector/oauth/second") {
		t.Fatal("HTTPS callback variant rejected")
	}
}

func TestExplicitOAuthRedirectsFromEnvironment(t *testing.T) {
	t.Setenv("GPTADMIN_OAUTH_ALLOWED_REDIRECTS", `["https://legacy.example/cb"]`)
	cfg := FromEnv()
	if len(cfg.OAuthAllowedRedirects) != 1 || cfg.OAuthAllowedRedirects[0] != "https://legacy.example/cb" {
		t.Fatal("exact callback was not loaded from the protected environment")
	}
}

func TestOAuthAuthorizeUsesNodePublicResourceWhenListenerOriginIsLoopback(t *testing.T) {
	s := New(Config{
		PublicOrigin:   "http://127.0.0.1:19001",
		MCPResource:    "http://127.0.0.1:19001",
		NodePublicURL:  "https://mcp.bezrabotnyi.com",
		DefaultTimeout: time.Second,
		PollMaxTimeout: time.Second,
	})
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {"gptadmin-c361957b4b45fb29303c17e8328e60d4"},
		"redirect_uri":          {"https://chatgpt.com/connector/oauth/XXtUNkchcwxx"},
		"resource":              {"https://mcp.bezrabotnyi.com"},
		"code_challenge":        {"challenge"},
		"code_challenge_method": {"S256"},
	}
	registerOAuthFixture(s, q)
	req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authorize status %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
}

func TestOAuthDiscoveryUsesNodePublicOriginWhenListenerOriginIsLoopback(t *testing.T) {
	s := New(Config{PublicOrigin: "http://127.0.0.1:19001", NodePublicURL: "https://mcp.bezrabotnyi.com"})
	req := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("discovery status %d", rec.Code)
	}
	var metadata map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata["issuer"] != "https://mcp.bezrabotnyi.com" {
		t.Fatalf("issuer = %v", metadata["issuer"])
	}
}
