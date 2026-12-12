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
	// The owner restricts a new connection with the rights tree.
	if !strings.Contains(page.Body.String(), `name="rights_files"`) || !strings.Contains(page.Body.String(), `name="rights_new_machines"`) ||
		!strings.Contains(page.Body.String(), `id="rights-machines"`) || !strings.Contains(page.Body.String(), "Не может управлять доступом") {
		t.Fatalf("owner did not see the rights tree (HTTP %d)", page.Code)
	}
	if normal := request(http.MethodGet, path, "", "", nil); strings.Contains(normal.Body.String(), `name="rights_files"`) {
		t.Fatal("unauthenticated page offered the rights tree")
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
	if page := request(http.MethodGet, path, "", "", owner); !strings.Contains(page.Body.String(), `name="rights_files"`) {
		t.Fatal("failed PKCE consumed onboarding")
	}
	authorized = request(http.MethodPost, "/oauth/authorize", form.Encode(), origin, owner)
	callback, err = url.Parse(authorized.Header().Get("Location"))
	if err != nil || authorized.Code != http.StatusFound {
		t.Fatal("second authorization failed", authorized.Code, err)
	}
	form.Set("code", callback.Query().Get("code"))
	form.Set("code_verifier", verifier)
	initial := request(http.MethodPost, "/oauth/token", form.Encode(), "", nil)
	var initialToken struct {
		RefreshToken string `json:"refresh_token"`
	}
	if initial.Code != http.StatusOK || json.Unmarshal(initial.Body.Bytes(), &initialToken) != nil || initialToken.RefreshToken == "" {
		t.Fatal("token exchange failed", initial.Code)
	}
	grant, ok := s.oauthRefreshTokenRecord(initialToken.RefreshToken, form.Get("client_id"), origin)
	if !ok || grant.OAuthBindingID == "" {
		t.Fatal("missing connection")
	}
	path += "&connection_id=" + grant.OAuthBindingID
	form.Set("connection_id", grant.OAuthBindingID)
	page = request(http.MethodGet, path, "", "", owner)
	form.Set("consent", oauthPageForm(page.Body.String(), nil).Get("consent"))
	// The rights screen of an existing connection, signed in: current rights,
	// three choices, one confirmation — no review page and no second password.
	if !strings.Contains(page.Body.String(), `name="reconnect_choice" value="keep" checked`) || strings.Contains(page.Body.String(), "Проверить права") {
		t.Fatal("existing connection lacks the rights screen")
	}
	editPath := path + "&gptadmin_edit=1"
	if anonymous := request(http.MethodGet, editPath, "", "", nil); strings.Contains(anonymous.Body.String(), `name="reconnect_action"`) {
		t.Fatal("anonymous browser can obtain an edit token")
	}
	edit := request(http.MethodGet, editPath, "", "", owner)
	reconnectToken := regexp.MustCompile(`name="reconnect_token" value="([^"]+)"`)
	match = reconnectToken.FindStringSubmatch(edit.Body.String())
	if len(match) != 2 {
		t.Fatal("owner edit token missing")
	}
	for _, key := range []string{"manage_connections", "code", "code_verifier", "customize_access"} {
		form.Del(key)
	}
	form.Set("reconnect_action", "change")
	form.Set("reconnect_token", match[1])
	form.Set("reconnect_choice", "custom")
	if denied := request(http.MethodPost, "/oauth/authorize", form.Encode(), origin, nil); denied.Code != http.StatusForbidden {
		t.Fatal("ordinary browser changed rights", denied.Code)
	}
	form.Set("customize_access", "on")
	approved := request(http.MethodPost, "/oauth/authorize", form.Encode(), origin, owner)
	if approved.Code != http.StatusFound {
		t.Fatal("owner change was not confirmed", approved.Code, approved.Body.String()[:min(len(approved.Body.String()), 300)])
	}
	if replay := request(http.MethodPost, "/oauth/authorize", form.Encode(), origin, owner); replay.Code != http.StatusForbidden {
		t.Fatal("confirmation replayed before exchange", replay.Code)
	}
	callback, err = url.Parse(approved.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	form.Set("code", callback.Query().Get("code"))
	form.Set("code_verifier", verifier)
	if token := request(http.MethodPost, "/oauth/token", form.Encode(), "", nil); token.Code != http.StatusOK {
		t.Fatal("reconnect token exchange failed", token.Code, token.Body.String())
	}
	s.mu.Lock()
	role := s.oauthClients[grant.OAuthBindingID].Role
	boundProfile := s.oauthClients[grant.OAuthBindingID].ProfileID
	s.mu.Unlock()
	if role != "client" || boundProfile == "" {
		t.Fatalf("a reconnect edit must leave an ordinary client with a profile: role=%q profile=%q", role, boundProfile)
	}
	// The same screen can pick the approved profile back: one POST, redirect.
	expiredPage := request(http.MethodGet, path, "", "", owner)
	match = reconnectToken.FindStringSubmatch(expiredPage.Body.String())
	if len(match) != 2 {
		t.Fatal("expired connection lacks the rights screen")
	}
	reExpired := url.Values{}
	reExpired.Set("connection_id", grant.OAuthBindingID)
	for _, k := range []string{"client_id", "redirect_uri", "scope", "resource", "code_challenge", "code_challenge_method", "state", "consent", "onboarding_token"} {
		reExpired.Set(k, form.Get(k))
	}
	reExpired.Set("reconnect_action", "change")
	reExpired.Set("reconnect_token", match[1])
	reExpired.Set("reconnect_choice", "profile")
	reExpired.Set("reconnect_profile", boundProfile)
	again := request(http.MethodPost, "/oauth/authorize", reExpired.Encode(), origin, owner)
	if again.Code != http.StatusFound {
		t.Fatal("the chosen profile was not accepted", again.Code, again.Body.String()[:min(len(again.Body.String()), 300)])
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {form.Get("client_id")}, "refresh_token": {initialToken.RefreshToken}, "resource": {origin}}
	if old := request(http.MethodPost, "/oauth/token", refresh.Encode(), "", nil); old.Code != http.StatusBadRequest {
		t.Fatal("superseded refresh credential remained valid", old.Code)
	}
	if replay := request(http.MethodPost, "/oauth/token", form.Encode(), "", nil); replay.Code != http.StatusBadRequest {
		t.Fatal("reconnect code replayed", replay.Code)
	}
}

func TestOAuthOnboardingUsesOnlyEachMachinesFolders(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	for _, name := range []string{"first", "second"} {
		id := "shell:" + name
		s.agents[id] = &Agent{AgentID: id, Name: name, Kind: "virtual_shell", Status: "online", Meta: map[string]any{
			"approved": true, "server_id": name, "fingerprint": name + "-key", "filesystem_acl_version": 1,
		}}
	}
	agents := targetAgentMap(s.publicAgentsLocked(nil))
	first := oauthMachineIdentity("shell:first", agents)
	second := oauthMachineIdentity("shell:second", agents)
	if first == "" || second == "" {
		t.Fatal("test machines are not verified")
	}
	r := httptest.NewRequest(http.MethodPost, "/oauth/authorize", nil)
	r.PostForm = url.Values{"file_access": {"read"}, "file_scope": {"folders"}, "machine_scope": {"selected"},
		"machine": {first, second}, "folders_" + first: {"/only/first"}, "folders_" + second: {"/only/second"}}
	grant, err := s.oauthOnboardingProfile(r, "gptadmin.read")
	if err != nil {
		t.Fatal(err)
	}
	withProfile := requestWithAccessProfile(r, s.resolveAccessProfileTargets(grant.Profile))
	s.accessProfiles[grant.Profile.ID] = grant.Profile
	for target, want := range map[string]string{"shell:first": "/only/first", "shell:second": "/only/second"} {
		policy, err := filesystemACLForRequest(withProfile, target, "system_inspect", map[string]any{"action": "read_file"})
		if err != nil || policy == nil || policy.ReadRoots == nil || len(*policy.ReadRoots) != 1 || (*policy.ReadRoots)[0] != want || policy.WriteRoots != nil {
			t.Fatalf("%s did not get its own read-only folder: %+v, %v", target, policy, err)
		}
	}
	args := map[string]any{"action": "read_file", "path": "/only/first/marker"}
	policy, err := filesystemACLForRequest(withProfile, "shell:first", "system_inspect", args)
	if err != nil {
		t.Fatal(err)
	}
	policy.JobID = "folder-read"
	job := &shellJob{ID: policy.JobID, Server: "first", ToolName: policy.Tool, Arguments: args, FilesystemACL: policy}
	if err := s.validateFilesystemACLJobLocked(job, policy.ArgumentsSHA256); err != nil {
		t.Fatalf("valid queued read was refused: %v", err)
	}
	s.agents["shell:first"].Meta["fingerprint"] = "replacement-key"
	if err := s.validateFilesystemACLJobLocked(job, policy.ArgumentsSHA256); err == nil {
		t.Fatal("a replacement machine inherited the original machine's queued read")
	}
	s.agents["shell:first"].Meta["fingerprint"] = "first-key"
	if _, err := filesystemACLForRequest(withProfile, "shell:unselected", "system_inspect", nil); err == nil {
		t.Fatal("unselected machine received a filesystem policy")
	}
	r.PostForm.Del("folders_" + second)
	if _, err := s.oauthOnboardingProfile(r, "gptadmin.read"); err == nil {
		t.Fatal("a selected machine without folders was accepted")
	}
	r.PostForm.Set("machine_scope", "fleet")
	r.PostForm.Set("future_machines_ack", "on")
	if _, err := s.oauthOnboardingProfile(r, "gptadmin.read"); err == nil {
		t.Fatal("folder scope granted future machines")
	}
	r.PostForm.Set("file_scope", "all")
	r.PostForm.Del("future_machines_ack")
	if _, err := s.oauthOnboardingProfile(r, "gptadmin.read"); err == nil {
		t.Fatal("fleet granted without explicit acknowledgement")
	}
	r.PostForm.Set("future_machines_ack", "on")
	if grant, err := s.oauthOnboardingProfile(r, "gptadmin.read"); err != nil || !grant.Profile.ApprovedFleet {
		t.Fatalf("explicit all-files fleet was refused: %v", err)
	}
}

func TestOAuthReconnectRejectsConcurrentCeilingChanges(t *testing.T) {
	const clientID, redirect = "test-client", "https://app.example/callback"
	for _, change := range []string{"revoked", "role", "current profile", "reviewed profile"} {
		t.Run(change, func(t *testing.T) {
			s := New(Config{ConfigDir: t.TempDir(), OAuthClientSecret: "fixture"})
			current := AccessProfile{ID: "current", Name: "Current", Version: 1, AccessMode: accessModeFull}
			reviewed := AccessProfile{ID: "reviewed", Name: "Reviewed", Version: 1, AccessMode: accessModeReadonly}
			_, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
				profiles[current.ID], profiles[reviewed.ID] = current, reviewed
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			client := oauthClientMetadata{CreatedAt: 1, ProfileID: current.ID, Role: "client", RedirectURIs: []string{redirect}}
			s.mu.Lock()
			s.oauthClients[clientID] = client
			err = s.saveOAuthClientsStateLocked()
			s.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			profiles, err := s.accessProfilesSnapshot()
			if err != nil {
				t.Fatal(err)
			}
			choice := &oauthReconnectChoice{Before: oauthReconnectBefore(client, profiles), Expires: time.Now().Add(time.Minute).Unix(), Existing: true,
				Grant: &oauthOnboardingGrant{Profile: profiles[reviewed.ID]}}
			if change == "revoked" || change == "role" {
				if change == "role" {
					client.Role = "admin"
				} else {
					client.Revoked = true
				}
				s.mu.Lock()
				s.oauthClients[clientID] = client
				err = s.saveOAuthClientsStateLocked()
				s.mu.Unlock()
			} else {
				id := current.ID
				if change == "reviewed profile" {
					id = reviewed.ID
				}
				_, err = s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
					p := profiles[id]
					p.Version++
					profiles[id] = p
					return nil
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			code := oauthCode{ClientID: clientID, RedirectURI: redirect, Reconnect: choice}
			if err := s.completeOAuthReconnect(code); err != errOAuthReconnectChanged {
				t.Fatalf("stale choice was not rejected: %v", err)
			}
			if got := s.oauthClients[clientID]; got.ProfileID != current.ID || got.ConsentRevision != "" || got.Role != client.Role || got.Revoked != client.Revoked {
				t.Fatal("stale consent changed active client")
			}
		})
	}
}

func TestOAuthReconnectKeepPreservesStoredRole(t *testing.T) {
	const clientID, redirect = "test-client", "https://app.example/callback"
	for _, role := range []string{"", "client", "admin", "owner"} {
		t.Run("role="+role, func(t *testing.T) {
			s := New(Config{OAuthClientSecret: "fixture"})
			before := oauthClientMetadata{CreatedAt: 1, Role: role, RedirectURIs: []string{redirect}}
			s.mu.Lock()
			s.oauthClients[clientID] = before
			s.mu.Unlock()
			choice := &oauthReconnectChoice{Before: oauthReconnectBefore(before, nil), Expires: time.Now().Add(time.Minute).Unix()}
			code := oauthCode{ClientID: clientID, RedirectURI: redirect, Reconnect: choice}
			if err := s.completeOAuthReconnect(code); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			after := s.oauthClients[clientID]
			s.mu.Unlock()
			if oauthReconnectBefore(after, nil) != choice.Before {
				t.Fatal("keep reconnect modified stored permissions or identity")
			}
		})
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
