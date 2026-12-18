package hub

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestOAuthConditionalRevokePreservesSameRegistrationSibling(t *testing.T) {
	const origin = "https://hub.example"
	const resource = origin + "/mcp"
	const registration = "same-registration"
	const owner = "fixture-owner"
	const callback = origin + "/callback"
	const scope = "gptadmin.read offline_access"
	dir := physicalTempDir(t)
	server := authContinuityNodeAt(t, dir, "writer", "", "revoke-isolation-node")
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
	removed, retained := issue("Work"), issue("Personal")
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

	initialize(removed.access, http.StatusOK)
	initialize(retained.access, http.StatusOK)
	before := access(retained.id)
	revoke := oauthInventoryRequest(t, server, http.MethodDelete, "/admin/api/clients/"+removed.id, owner, map[string]any{
		"binding_revision": access(removed.id)["binding_revision"], "confirm": true, "request_key": "oauth-same-registration-revoke",
	})
	if revoke.Code != http.StatusOK {
		t.Fatalf("conditional revoke: HTTP %d: %s", revoke.Code, strings.TrimSpace(revoke.Body.String()))
	}

	initialize(removed.access, http.StatusUnauthorized)
	initialize(retained.access, http.StatusOK)

	// Reopen durable state before verifying so an in-memory denial is not sufficient.
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	server = authContinuityNodeAt(t, dir, "writer", "", "revoke-isolation-node")
	if got := access(removed.id)["state"]; got != "revoked" {
		t.Fatalf("revoked binding state after restart: %v", got)
	}
	after := access(retained.id)
	for _, field := range []string{"state", "role", "profile_id", "profile_version", "binding_revision"} {
		if before[field] != after[field] {
			t.Fatalf("sibling %s changed after revocation", field)
		}
	}
	initialize(removed.access, http.StatusUnauthorized)
	refresh(removed, http.StatusBadRequest)
	initialize(retained.access, http.StatusOK)
	rotated := refresh(retained, http.StatusOK)
	initialize(rotated.access, http.StatusOK)
	refresh(retained, http.StatusBadRequest)
}
