package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestOwnerBindingRequiresConfirmedCurrentRevisions(t *testing.T) {
	s := New(Config{CtlToken: "ctl", ConfigDir: t.TempDir(), OAuthClientSecret: "fixture", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example", OAuthPermissiveRedirects: true})
	for _, id := range []string{"a", "b"} {
		p := map[string]any{"id": id, "access_mode": "full", "allowed_targets": []string{"*"}, "allowed_tools": []string{"*"}}
		if got := accessProfileTestRequest(t, s, http.MethodPut, "/admin/api/access-profiles/"+id, p, map[string]string{"If-Match": "*"}); got.Code != 200 {
			t.Fatalf("create profile %s: %d %s", id, got.Code, got.Body.String())
		}
	}
	registered := accessProfileTestRequest(t, s, http.MethodPost, "/register", map[string]any{"redirect_uris": []string{"https://client.example/callback"}}, nil)
	var client struct {
		ClientID string `json:"client_id"`
	}
	if registered.Code != 201 || json.Unmarshal(registered.Body.Bytes(), &client) != nil || client.ClientID == "" {
		t.Fatalf("register: %d", registered.Code)
	}
	path := "/admin/api/client-bindings/" + url.PathEscape(client.ClientID)
	put := func(body map[string]any) int {
		return accessProfileTestRequest(t, s, http.MethodPut, path, body, nil).Code
	}
	if got := put(map[string]any{"profile_id": "a"}); got != http.StatusPreconditionRequired {
		t.Fatalf("legacy unconfirmed bind: got %d, want 428", got)
	}
	body := func(id string, profileVersion, bindingRevision int, confirmed bool) map[string]any {
		return map[string]any{"profile_id": id, "profile_version": profileVersion, "binding_revision": bindingRevision, "confirm": confirmed}
	}
	if got := put(body("a", 1, 0, false)); got != http.StatusPreconditionRequired {
		t.Fatalf("unconfirmed bind: %d", got)
	}
	if got := put(body("a", 2, 0, true)); got != http.StatusPreconditionFailed {
		t.Fatalf("stale profile: %d", got)
	}
	if got := put(body("a", 1, 0, true)); got != http.StatusOK {
		t.Fatalf("initial bind: %d", got)
	}
	if got := put(body("b", 1, 1, true)); got != http.StatusOK {
		t.Fatalf("rebind: %d", got)
	}
	if got := put(body("a", 1, 2, true)); got != http.StatusOK {
		t.Fatalf("rebind to original: %d", got)
	}
	if got := put(body("b", 1, 1, true)); got != http.StatusPreconditionFailed {
		t.Fatalf("stale ABA replay: %d", got)
	}
	if got := accessProfileTestRequest(t, s, http.MethodDelete, path, nil, nil).Code; got != http.StatusPreconditionRequired {
		t.Fatalf("unconfirmed unbind: %d", got)
	}
	for _, role := range []string{"admin", "client"} {
		if got := accessProfileTestRequest(t, s, http.MethodPut, "/admin/api/client-roles/"+url.PathEscape(client.ClientID), map[string]any{"role": role}, nil).Code; got != http.StatusOK {
			t.Fatalf("change role: %d", got)
		}
	}
	if got := put(body("b", 1, 3, true)); got != http.StatusPreconditionFailed {
		t.Fatalf("stale role ABA replay: %d", got)
	}
	updatedProfile := map[string]any{"id": "b", "access_mode": "readonly", "allowed_targets": []string{"hub"}, "allowed_tools": []string{"discover"}}
	if got := accessProfileTestRequest(t, s, http.MethodPut, "/admin/api/access-profiles/b", updatedProfile, map[string]string{"If-Match": `"1"`}).Code; got != http.StatusOK {
		t.Fatalf("update profile: %d", got)
	}
	if got := put(body("b", 1, 5, true)); got != http.StatusPreconditionFailed {
		t.Fatalf("stale edited profile accepted: %d", got)
	}
	if got := accessProfileTestRequest(t, s, http.MethodDelete, path, map[string]any{"binding_revision": 5, "confirm": true}, nil).Code; got != http.StatusOK {
		t.Fatalf("confirmed unbind: %d", got)
	}
}

func TestBindingRequiresOwnerAndRejectsRevokedClient(t *testing.T) {
	s := New(Config{CtlToken: "ctl", ConfigDir: t.TempDir(), OAuthClientSecret: "fixture", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example", OAuthPermissiveRedirects: true})
	p := map[string]any{"id": "policy", "access_mode": "full", "allowed_targets": []string{"*"}, "allowed_tools": []string{"*"}}
	if got := accessProfileTestRequest(t, s, http.MethodPut, "/admin/api/access-profiles/policy", p, map[string]string{"If-Match": "*"}); got.Code != 200 {
		t.Fatalf("profile: %d", got.Code)
	}
	registered := accessProfileTestRequest(t, s, http.MethodPost, "/register", map[string]any{"redirect_uris": []string{"https://client.example/callback"}}, nil)
	var target struct {
		ClientID string `json:"client_id"`
	}
	if registered.Code != 201 || json.Unmarshal(registered.Body.Bytes(), &target) != nil {
		t.Fatalf("register: %d", registered.Code)
	}
	issue := func(role string) string {
		t.Helper()
		w := accessProfileTestRequest(t, s, http.MethodPost, "/admin/api/mcp/issue-token", map[string]any{"client_id": "fixture-" + role, "role": role, "access_mode": "full"}, nil)
		var result struct {
			AccessToken string `json:"access_token"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.AccessToken == "" {
			t.Fatalf("issue %s: %d", role, w.Code)
		}
		return result.AccessToken
	}
	admin, owner := issue("admin"), issue("owner")
	call := func(token string, revision int) int {
		body, _ := json.Marshal(map[string]any{"profile_id": "policy", "profile_version": 1, "binding_revision": revision, "confirm": true})
		req := httptest.NewRequest(http.MethodPut, "/admin/api/client-bindings/"+url.PathEscape(target.ClientID), bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w.Code
	}
	if got := call(admin, 0); got != http.StatusForbidden {
		t.Fatalf("admin changed binding: %d", got)
	}
	if got := call(owner, 0); got != http.StatusOK {
		t.Fatalf("owner bind: %d", got)
	}
	_, refresh, err := s.issueOAuthRefreshToken(target.ClientID, "https://hub.example", "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	target.ClientID = refresh.ID
	if got := call(owner, 0); got != http.StatusConflict {
		t.Fatalf("refresh history was editable: %d", got)
	}
	issued := accessProfileTestRequest(t, s, http.MethodPost, "/admin/api/mcp/issue-token", map[string]any{"client_id": "ordinary", "access_mode": "full"}, nil)
	var ordinary struct {
		TokenID string `json:"token_id"`
	}
	if issued.Code != 200 || json.Unmarshal(issued.Body.Bytes(), &ordinary) != nil {
		t.Fatalf("issue ordinary: %d", issued.Code)
	}
	target.ClientID = ordinary.TokenID
	if got := accessProfileTestRequest(t, s, http.MethodDelete, "/admin/api/clients/"+url.PathEscape(target.ClientID), nil, nil).Code; got != http.StatusOK {
		t.Fatalf("revoke: %d", got)
	}
	if got := call(owner, 0); got != http.StatusConflict && got != http.StatusPreconditionFailed {
		t.Fatalf("revoked target accepted: %d", got)
	}
}

func TestConcurrentOwnerBindingUsesWriterCAS(t *testing.T) {
	cfg := Config{CtlToken: "ctl", ConfigDir: t.TempDir(), OAuthClientSecret: "fixture", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example", OAuthPermissiveRedirects: true}
	a := New(cfg)
	for _, id := range []string{"a", "b"} {
		p := map[string]any{"id": id, "access_mode": "full", "allowed_targets": []string{"*"}, "allowed_tools": []string{"*"}}
		if got := accessProfileTestRequest(t, a, http.MethodPut, "/admin/api/access-profiles/"+id, p, map[string]string{"If-Match": "*"}); got.Code != 200 {
			t.Fatalf("profile: %d", got.Code)
		}
	}
	registered := accessProfileTestRequest(t, a, http.MethodPost, "/register", map[string]any{"redirect_uris": []string{"https://client.example/callback"}}, nil)
	var target struct {
		ClientID string `json:"client_id"`
	}
	if registered.Code != 201 || json.Unmarshal(registered.Body.Bytes(), &target) != nil {
		t.Fatalf("register: %d", registered.Code)
	}
	b := New(cfg)
	start := make(chan struct{})
	results := make(chan int, 2)
	for i, s := range []*Server{a, b} {
		go func(s *Server, profile string) {
			<-start
			body, _ := json.Marshal(map[string]any{"profile_id": profile, "profile_version": 1, "binding_revision": 0, "confirm": true})
			req := httptest.NewRequest(http.MethodPut, "/admin/api/client-bindings/"+url.PathEscape(target.ClientID), bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer ctl")
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			results <- w.Code
		}(s, []string{"a", "b"}[i])
	}
	close(start)
	x, y := <-results, <-results
	if !((x == http.StatusOK && y == http.StatusPreconditionFailed) || (y == http.StatusOK && x == http.StatusPreconditionFailed)) {
		t.Fatalf("concurrent writes must have one winner and one stale rejection: %d, %d", x, y)
	}
}

func TestBindingOwnerFenceRejectsCrossProcessRoleABA(t *testing.T) {
	cfg := Config{CtlToken: "ctl", ConfigDir: t.TempDir(), OAuthClientSecret: "fixture", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"}
	a := New(cfg)
	issued := accessProfileTestRequest(t, a, http.MethodPost, "/admin/api/mcp/issue-token", map[string]any{"client_id": "owner", "role": "owner", "access_mode": "full"}, nil)
	var token struct {
		TokenID string `json:"token_id"`
	}
	if issued.Code != 200 || json.Unmarshal(issued.Body.Bytes(), &token) != nil {
		t.Fatalf("issue owner: %d", issued.Code)
	}
	b := New(cfg)
	for _, role := range []string{"admin", "owner"} {
		if got := accessProfileTestRequest(t, b, http.MethodPut, "/admin/api/client-roles/"+url.PathEscape(token.TokenID), map[string]any{"role": role}, nil).Code; got != 200 {
			t.Fatalf("role change: %d", got)
		}
	}
	called := false
	a.mu.Lock()
	err := a.withBindingOwnerFenceLocked(bindingOwner{kind: "managed", id: token.TokenID, revision: 0, expires: time.Now().Add(time.Hour).Unix()}, "oauth", func() error { called = true; return nil })
	a.mu.Unlock()
	if !errors.Is(err, errAccessStateConflict) || called {
		t.Fatalf("stale owner role accepted: %v, called=%t", err, called)
	}
}

func TestDelegatedBindingCannotBypassOwnerConfirmation(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	body := bytes.NewBufferString(`{"profile_id":"policy","profile_version":1,"binding_revision":0,"confirm":true}`)
	req := requestWithAuthClaims(httptest.NewRequest(http.MethodPut, "/admin/api/client-bindings/target", body), map[string]any{"oauth_onboarded": true, "client_id": "delegate"})
	w := httptest.NewRecorder()
	s.adminClientBinding(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("delegate bypassed owner confirmation: %d", w.Code)
	}
}
