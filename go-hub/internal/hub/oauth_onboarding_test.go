package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestOAuthOnboardingOwnerControl(t *testing.T) {
	const origin = "https://hub.example"
	const redirect = "https://app.example/callback"
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: "pw", OAuthClientSecret: "secret", PublicOrigin: origin, MCPResource: origin})
	h := s.Handler()
	request := func(method, path, body, requestOrigin string, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		if path == "/register" {
			r.Header.Set("Content-Type", "application/json")
		} else {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if requestOrigin != "" {
			r.Header.Set("Origin", requestOrigin)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	registered := request(http.MethodPost, "/register", `{"redirect_uris":["`+redirect+`"],"role":"owner","manage_connections":true}`, "", nil)
	var registration map[string]any
	if registered.Code != 201 || json.Unmarshal(registered.Body.Bytes(), &registration) != nil {
		t.Fatal("DCR failed", registered.Code)
	}
	verifier := strings.Repeat("a", 43)
	form := url.Values{"client_id": {firstString(registration, "client_id")}, "redirect_uri": {redirect}, "resource": {origin}, "scope": {"gptadmin.read gptadmin.exec"}, "code_challenge": {pkceChallenge(verifier)}, "code_challenge_method": {"S256"}, "manage_connections": {"on"}}
	path := "/oauth/authorize?" + form.Encode()
	owner := &http.Cookie{Name: adminSessionCookieName, Value: s.signAdminSession(time.Now().Add(time.Hour))}
	page := request(http.MethodGet, path, "", "", owner)
	if !strings.Contains(page.Body.String(), "На каких машинах") || !strings.Contains(page.Body.String(), "Cannot manage access") {
		t.Fatalf("owner did not see onboarding controls/default effect (HTTP %d)", page.Code)
	}
	if normal := request(http.MethodGet, path, "", "", nil); strings.Contains(normal.Body.String(), `name="manage_connections"`) {
		t.Fatal("unauthenticated page offered delegation")
	}
	match := regexp.MustCompile(`name="consent" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if len(match) != 2 {
		t.Fatal("missing consent token")
	}
	form.Set("consent", match[1])
	match = regexp.MustCompile(`name="onboarding_token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if len(match) != 2 {
		t.Fatal("missing owner onboarding token")
	}
	form.Set("onboarding_token", match[1])
	form.Set("customize_access", "on")
	form.Set("file_access", "none")
	if denied := request(http.MethodPost, "/oauth/authorize", form.Encode(), "https://app.example", owner); denied.Code != http.StatusForbidden {
		t.Fatalf("cross-origin selection status = %d", denied.Code)
	}
	authorized := request(http.MethodPost, "/oauth/authorize", form.Encode(), origin, owner)
	if authorized.Code != http.StatusFound {
		t.Fatal("owner authorization failed", authorized.Code, authorized.Body.String())
	}
	callback, err := url.Parse(authorized.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	form.Set("code", callback.Query().Get("code"))
	form.Set("code_verifier", "wrong")
	if denied := request(http.MethodPost, "/oauth/token", form.Encode(), "", nil); denied.Code != http.StatusBadRequest {
		t.Fatalf("bad PKCE status = %d", denied.Code)
	}
	if page := request(http.MethodGet, path, "", "", owner); !strings.Contains(page.Body.String(), "На каких машинах") {
		t.Fatal("failed PKCE consumed onboarding")
	}
}

func TestOAuthDelegatedIssueUsesApprovedProfileRevision(t *testing.T) {
	const origin = "https://hub.example"
	s := New(Config{AdminPassword: "pw", OAuthClientSecret: "secret", PublicOrigin: origin, MCPResource: origin})
	s.oauthClients["delegate"] = oauthClientMetadata{Onboarded: true, ProfileID: "caller", Delegate: &oauthDelegation{ProfileID: "reader", ProfileVersion: 1}}
	s.accessProfiles["caller"] = AccessProfile{ID: "caller", AccessMode: accessModeFull, AllowedTargets: []string{"hub"}, AllowedTools: []string{"access_clients"}}
	root := []string{"/tmp"}
	s.accessProfiles["reader"] = AccessProfile{ID: "reader", Version: 1, AccessMode: accessModeReadonly, AllowedTargets: []string{"file:fixture"},
		TargetIdentities: map[string]string{"file:fixture": "pinned"}, ReadRoots: &root}
	bearer, err := s.issueOAuthAccessToken("delegate", origin, "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	issue := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, origin+"/admin/api/mcp/issue-token", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	for _, body := range []string{
		`{"client_id":"new","profile_id":""}`,
		`{"client_id":"new","profile_id":"reader","role":"client"}`,
		`{"client_id":"new","profile_id":"reader","role":null}`,
		`{"client_id":"delegate","profile_id":"reader"}`,
		`{"client_id":"new","profile_id":"caller"}`,
	} {
		if w := issue(body); w.Code != http.StatusForbidden {
			t.Fatalf("unsafe issuance %s returned HTTP %d", body, w.Code)
		}
	}
	if w := issue(`{"client_id":"new","profile_id":"reader"}`); w.Code != http.StatusOK {
		t.Fatalf("approved issuance returned HTTP %d", w.Code)
	}
	if w := issue(`{"client_id":"new","profile_id":"reader"}`); w.Code != http.StatusForbidden {
		t.Fatalf("existing connection ID returned HTTP %d", w.Code)
	}
	p := s.accessProfiles["reader"]
	p.Version++
	s.accessProfiles[p.ID] = p
	if w := issue(`{"client_id":"fresh","profile_id":"reader"}`); w.Code != http.StatusForbidden {
		t.Fatalf("stale delegation returned HTTP %d", w.Code)
	}
}
