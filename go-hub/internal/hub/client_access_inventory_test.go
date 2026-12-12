package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestClientAccessOAuthRevocationPersistsAndIsScoped(t *testing.T) {
	s := authContinuityNode(t, "writer", "")
	s.mu.Lock()
	s.oauthClients["legacy-one"] = oauthClientMetadata{Role: "client", CreatedAt: 1, RedirectURIs: []string{"https://app.example/callback"}}
	s.oauthClients["legacy-two"] = oauthClientMetadata{Role: "client", CreatedAt: 1, RedirectURIs: []string{"https://app.example/callback"}}
	err := s.saveOAuthClientsStateLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	access, err := s.issueOAuthAccessToken("legacy-one", s.cfg.MCPResource, "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.issueOAuthAccessToken("legacy-two", s.cfg.MCPResource, "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	refresh, _, err := s.issueOAuthRefreshToken("legacy-one", s.cfg.MCPResource, "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	revision := s.oauthClients["legacy-one"].BindingRevision
	body, _ := json.Marshal(map[string]any{"binding_revision": revision, "confirm": true, "request_key": "revoke-one"})
	response := authContinuityHTTP(s, "DELETE", "/admin/api/clients/legacy-one", "fixture-owner", body)
	if response.Code != 200 {
		t.Fatalf("conditional revoke: %d %s", response.Code, response.Body.String())
	}
	if !s.oauthClients["legacy-one"].Revoked || s.oauthClients["legacy-two"].Revoked {
		t.Fatal("revocation scope changed")
	}
	if response := authContinuityHTTP(s, "GET", "/mcp", access, nil); response.Code != 401 {
		t.Fatalf("revoked access JWT still accepted: %d", response.Code)
	}
	if response := authContinuityHTTP(s, "GET", "/mcp", other, nil); response.Code != 200 {
		t.Fatalf("other connection affected: %d", response.Code)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {"legacy-one"}, "resource": {s.cfg.MCPResource}, "refresh_token": {refresh}}
	request := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	failed := httptest.NewRecorder()
	s.Handler().ServeHTTP(failed, request)
	if failed.Code != 400 || !strings.Contains(failed.Body.String(), `"error":"invalid_grant"`) {
		t.Fatalf("refresh revoke classification: %d %s", failed.Code, failed.Body.String())
	}
	repeated := authContinuityHTTP(s, "DELETE", "/admin/api/clients/legacy-one", "fixture-owner", body)
	if repeated.Code != 200 || repeated.Header().Get("X-Operation-ID") != response.Header().Get("X-Operation-ID") {
		t.Fatal("revoke retry did not recover its stable result")
	}
	if s.oauthClients["legacy-one"].BindingRevision != revision+1 {
		t.Fatal("revoke retry changed revision")
	}
	list := authContinuityHTTP(s, "GET", "/admin/api/clients?view=connections", "fixture-owner", nil)
	if list.Code != 200 || strings.Contains(list.Body.String(), `"id":"legacy-one"`) || strings.Contains(list.Body.String(), "oauth_refresh") {
		t.Fatalf("logical inventory leaks inactive/history: %d %s", list.Code, list.Body.String())
	}
	legacy := authContinuityHTTP(s, "DELETE", "/admin/api/clients/legacy-two", "fixture-owner", nil)
	if legacy.Code != 200 || !s.oauthClients["legacy-two"].Revoked {
		t.Fatalf("bodyless legacy OAuth revoke: %d %s", legacy.Code, legacy.Body.String())
	}
}
func TestClientAccessPureInventoryPaging(t *testing.T) {
	bundle := clientAccessPureFixture()
	rows := clientAccessInventory(bundle, true, true, true, nil, 1000)
	page, err := paginateClientAccess(rows, clientAccessPageOptions{Limit: 2})
	if err != nil || len(page.Clients) != 2 || page.NextCursor == "" || !page.TotalExact {
		t.Fatalf("first page=%+v err=%v", page, err)
	}
	for _, row := range page.Clients {
		if row.Status == "revoked" {
			t.Fatal("inactive connection in default view")
		}
	}
	next, err := paginateClientAccess(rows, clientAccessPageOptions{Limit: 2, Cursor: page.NextCursor})
	if err != nil || next.Snapshot != page.Snapshot || next.Clients[0].ID == page.Clients[0].ID {
		t.Fatalf("next page=%+v err=%v", next, err)
	}
	changed := append([]clientAccessInventoryRow(nil), rows...)
	changed[0].BindingRevision++
	if _, err := paginateClientAccess(changed, clientAccessPageOptions{Limit: 2, Cursor: page.NextCursor}); err == nil || err.Code != "snapshot_changed" {
		t.Fatal("cursor ignored changed authority")
	}
	for _, options := range []clientAccessPageOptions{{State: "invalid"}, {Limit: 201}, {Cursor: "bad cursor"}} {
		if _, err := paginateClientAccess(rows, options); err == nil {
			t.Fatal("invalid paging accepted")
		}
	}
	filtered, err := paginateClientAccess(rows, clientAccessPageOptions{State: "all", Query: "revoked"})
	if err != nil || filtered.Total != 1 || filtered.Clients[0].ID != "revoked" {
		t.Fatal("inactive lookup failed")
	}
}
func TestClientAccessPureContactAndOAuthClassification(t *testing.T) {
	now := time.Unix(1000, 0)
	events := []auditEvent{
		{Time: now.Format(time.RFC3339Nano), Name: "oauth_token_ok", Fields: map[string]any{"client_id": "oauth"}},
		{Time: now.Add(-time.Second).Format(time.RFC3339Nano), Name: "mcp_auth_ok", Fields: map[string]any{"jwt_claims": map[string]any{"jti": "managed"}, "client_id": "shared-display-name"}},
		{Time: now.Add(time.Hour).Format(time.RFC3339Nano), Name: "oauth_token_ok", Fields: map[string]any{"client_id": "future"}},
		{Time: now.Format(time.RFC3339Nano), Name: "oauth_token_denied", Fields: map[string]any{"client_id": "denied"}},
	}
	seen := clientAccessLastSeen(events, now.Unix())
	if seen["oauth:oauth"] != 1000 || seen["managed:managed"] != 999 || len(seen) != 2 {
		t.Fatalf("contact projection=%v", seen)
	}
	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{errOAuthConnectionInactive, 400, "invalid_grant"},
		{fmt.Errorf("wrapped: %w", errOAuthConnectionInactive), 400, "invalid_grant"},
		{errOAuthClientStateUnavailable, 503, "temporarily_unavailable"},
		{errors.New("signing failure"), 500, "server_error"},
	} {
		status, code, description := oauthAccessIssueFailure(test.err)
		if status != test.status || code != test.code || description == "" {
			t.Fatalf("OAuth classification=%d %s", status, code)
		}
	}
}
