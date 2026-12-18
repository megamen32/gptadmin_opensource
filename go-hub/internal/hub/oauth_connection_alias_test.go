package hub

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestOAuthAliasRetainsConnectionAuthority(t *testing.T) {
	const origin = "https://hub.example"
	const resource = origin + "/mcp"
	const registration = "same-registration"
	const owner = "fixture-owner"
	const callback = origin + "/callback"
	const scope = "gptadmin.read offline_access"
	dir := physicalTempDir(t)
	server := authContinuityNodeAt(t, dir, "writer", "", "alias-retains-authority-node")
	t.Cleanup(func() { _ = server.Close() })
	registerOAuthFixture(server, url.Values{"client_id": {registration}, "redirect_uri": {callback}})
	type credentials struct {
		id, access, refresh string
	}
	issue := func(alias string) credentials {
		t.Helper()
		code := oauthCode{ClientID: registration, ConnectionID: oauthBindingPrefix + newID(), RedirectURI: callback, Resource: resource, Scope: scope, Alias: alias}
		if err := server.completeOAuthConnection(code); err != nil {
			t.Fatal("seed binding:", err)
		}
		refresh, record, err := server.issueOAuthConnectionRefresh(code, resource, callback, nil)
		if err != nil {
			t.Fatal("seed refresh:", err)
		}
		access, err := server.issueOAuthConnectionToken(record)
		if err != nil {
			t.Fatal("seed access:", err)
		}
		return credentials{code.ConnectionID, access, refresh}
	}
	renamed, retained := issue("Work"), issue("Personal")
	initialize := func(token string, want int) {
		t.Helper()
		w := oauthInventoryRequest(t, server, http.MethodPost, "/mcp", token, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "isolation-test", "version": "1"}},
		})
		if w.Code != want {
			t.Fatalf("MCP initialize: HTTP %d, want %d", w.Code, want)
		}
	}
	access := func(id string) map[string]any {
		t.Helper()
		w := oauthInventoryRequest(t, server, http.MethodGet, "/admin/api/client-access/"+id, owner, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("connection read: HTTP %d", w.Code)
		}
		return decodeJSONObject(t, w.Body.String())["access"].(map[string]any)
	}
	refresh := func(current credentials, want int) credentials {
		t.Helper()
		form := url.Values{"grant_type": {"refresh_token"}, "client_id": {registration}, "resource": {resource}, "refresh_token": {current.refresh}}
		w := oauthInventoryRequestBody(t, server, http.MethodPost, "/oauth/token", "", form.Encode(), "application/x-www-form-urlencoded")
		if w.Code != want {
			t.Fatalf("OAuth refresh: HTTP %d, want %d", w.Code, want)
		}
		body := decodeJSONObject(t, w.Body.String())
		if want != http.StatusOK {
			if body["error"] != "invalid_grant" {
				t.Fatal("revoked OAuth refresh must return invalid_grant")
			}
			return credentials{}
		}
		return credentials{current.id, firstString(body, "access_token"), firstString(body, "refresh_token")}
	}

	initialize(renamed.access, http.StatusOK)
	before, sibling := access(renamed.id), access(retained.id)
	aliasRequest := map[string]any{
		"binding_revision": before["binding_revision"], "confirm": true, "request_key": "alias-rename-work",
		"expected_alias": "Work", "alias": "  Рабочий чат  ",
	}
	update := func(payload map[string]any, want int) {
		t.Helper()
		w := oauthInventoryRequest(t, server, http.MethodPut, "/admin/api/client-access/"+renamed.id, owner, payload)
		if w.Code != want {
			t.Fatalf("rename: HTTP %d want %d: %s", w.Code, want, strings.TrimSpace(w.Body.String()))
		}
	}
	update(aliasRequest, http.StatusOK)
	update(aliasRequest, http.StatusOK) // The same operation may be retried after losing its response.
	aliasRequest["request_key"] = "stale-alias-rename"
	update(aliasRequest, http.StatusPreconditionFailed)
	aliasRequest["alias"], aliasRequest["expected_alias"] = strings.Repeat("я", 41), "Рабочий чат"
	update(aliasRequest, http.StatusBadRequest)
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	server = authContinuityNodeAt(t, dir, "writer", "", "alias-retains-authority-node")
	after := access(renamed.id)
	if after["alias"] != "Рабочий чат" || access(retained.id)["alias"] != sibling["alias"] {
		t.Fatal("rename was not durable or affected a sibling")
	}
	for _, field := range []string{"client_id", "state", "role", "profile_id", "profile_version", "binding_revision"} {
		if before[field] != after[field] {
			t.Fatalf("rename changed %s", field)
		}
	}
	found := oauthInventoryRequest(t, server, http.MethodGet, "/admin/api/clients?view=connections&q="+url.QueryEscape("рабочий чат"), owner, nil)
	if found.Code != http.StatusOK {
		t.Fatalf("find a renamed connection: HTTP %d", found.Code)
	}
	rows := decodeJSONObject(t, found.Body.String())["clients"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != renamed.id {
		t.Fatal("inventory search did not return the renamed connection by alias")
	}
	initialize(renamed.access, http.StatusOK)
	initialize(refresh(renamed, http.StatusOK).access, http.StatusOK)
	initialize(refresh(retained, http.StatusOK).access, http.StatusOK)
}

func TestOAuthAliasInputMatchesConnectionCreation(t *testing.T) {
	const origin = "https://hub.example"
	const callback = "https://chat.openai.com/aip/g-123/oauth/callback"
	s := New(Config{ConfigDir: t.TempDir(), PublicOrigin: origin, MCPResource: origin + "/mcp", AdminPassword: "fixture-password", OAuthClientSecret: "fixture-signing"})
	t.Cleanup(func() { _ = s.Close() })
	const registration = "alias-registration"
	registerOAuthFixture(s, url.Values{"client_id": {registration}, "redirect_uri": {callback}})
	for _, pkce := range []bool{false, true} {
		query := url.Values{"response_type": {"code"}, "client_id": {registration}, "redirect_uri": {callback}, "resource": {origin + "/mcp"}}
		if pkce {
			query.Set("code_challenge", oauthInventoryPKCE(strings.Repeat("a", 43)))
			query.Set("code_challenge_method", "S256")
		}
		r := httptest.NewRequest(http.MethodGet, origin+"/oauth/authorize?"+query.Encode(), nil)
		r.Header.Set("Accept", "text/html")
		r.AddCookie(&http.Cookie{Name: adminSessionCookieName, Value: s.signAdminSession(time.Now().Add(time.Hour))})
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "name=\"connection_alias\"") != pkce {
			t.Fatalf("OAuth consent with PKCE=%v, status=%d, alias field must match binding support", pkce, w.Code)
		}
		// Submit the same official consent form; signed browser consent and
		// PKCE are the only route that can mint a named connection.
		query.Set("consent", s.oauthConsentToken(query))
		query.Set("connection_alias", "Работа & тест")
		post := httptest.NewRequest(http.MethodPost, origin+"/oauth/authorize", strings.NewReader(query.Encode()))
		post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		post.Header.Set("Origin", origin)
		post.AddCookie(&http.Cookie{Name: adminSessionCookieName, Value: s.signAdminSession(time.Now().Add(time.Hour))})
		approved := httptest.NewRecorder()
		s.Handler().ServeHTTP(approved, post)
		if approved.Code != http.StatusFound {
			t.Fatalf("OAuth consent with PKCE=%v: HTTP %d: %s", pkce, approved.Code, approved.Body.String())
		}
		if pkce {
			code := oauthInventoryRedirectCode(t, approved.Header().Get("Location"))
			form := url.Values{"grant_type": {"authorization_code"}, "client_id": {registration}, "redirect_uri": {callback}, "resource": {origin + "/mcp"}, "code": {code}, "code_verifier": {strings.Repeat("a", 43)}}
			token := oauthInventoryRequestBody(t, s, http.MethodPost, "/oauth/token", "", form.Encode(), "application/x-www-form-urlencoded")
			if token.Code != http.StatusOK {
				t.Fatalf("named connection token exchange: HTTP %d", token.Code)
			}
			reconnect := httptest.NewRecorder()
			s.Handler().ServeHTTP(reconnect, r)
			if !strings.Contains(reconnect.Body.String(), "Работа &amp; тест</a>") || !strings.Contains(reconnect.Body.String(), "connection_id=oauth-connection-") {
				t.Fatal("modern reconnect must list the escaped alias of its exact binding")
			}
		}
	}
}
