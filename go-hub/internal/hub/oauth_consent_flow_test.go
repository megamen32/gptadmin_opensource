package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// oauthBrowser drives the consent screens the way a browser does: it follows
// redirects, keeps cookies and submits exactly the fields the page carries
// (hidden inputs, checked boxes, first options of selects; disabled fields
// are not sent). Live 2026-12-11 the hand-built form POSTs of the older tests
// passed while the real page could not reconnect: nothing had submitted the
// page itself.
type oauthBrowser struct {
	t       *testing.T
	handler http.Handler
	origin  string
	jar     map[string]*http.Cookie
}

func newOAuthBrowser(t *testing.T, handler http.Handler, origin string) *oauthBrowser {
	return &oauthBrowser{t: t, handler: handler, origin: origin, jar: map[string]*http.Cookie{}}
}

func (b *oauthBrowser) send(r *http.Request) *httptest.ResponseRecorder {
	b.t.Helper()
	for _, cookie := range b.jar {
		r.AddCookie(cookie)
	}
	r.Header.Set("Accept", "text/html,application/xhtml-html")
	w := httptest.NewRecorder()
	b.handler.ServeHTTP(w, r)
	for _, cookie := range w.Result().Cookies() {
		if cookie.MaxAge < 0 {
			delete(b.jar, cookie.Name)
		} else {
			b.jar[cookie.Name] = cookie
		}
	}
	return w
}

func (b *oauthBrowser) get(path string) *httptest.ResponseRecorder {
	return b.send(httptest.NewRequest(http.MethodGet, b.origin+path, nil))
}

// submit sends the form of the page with the owner's edits applied: a value
// sets or adds a field, an empty value removes it, "check:<radio>" selects
// that radio button instead of the checked one.
func (b *oauthBrowser) submit(page string, edits map[string]string) *httptest.ResponseRecorder {
	b.t.Helper()
	r := httptest.NewRequest(http.MethodPost, b.origin+"/oauth/authorize", strings.NewReader(oauthPageForm(page, edits).Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", b.origin)
	return b.send(r)
}

var (
	oauthTagAttributes = regexp.MustCompile(`([a-z-]+)(?:="([^"]*)")?`)
	oauthPageInput     = regexp.MustCompile(`<input ([^>]*)>`)
	oauthPageSelect    = regexp.MustCompile(`<select name="([^"]+)"([^>]*)>(.*?)</select>`)
	oauthPageOption    = regexp.MustCompile(`<option ([^>]*)>`)
)

// oauthPageForm is pure: the fields a browser sends for the first form of
// the page, with the edits applied.
func oauthPageForm(page string, edits map[string]string) url.Values {
	form := url.Values{}
	checked, radios := map[string]bool{}, map[string]bool{}
	for _, tag := range oauthPageInput.FindAllStringSubmatch(page, -1) {
		attributes := map[string]string{}
		for _, attribute := range oauthTagAttributes.FindAllStringSubmatch(tag[1], -1) {
			attributes[attribute[1]] = attribute[2]
		}
		name, kind, value := attributes["name"], attributes["type"], attributes["value"]
		if _, disabled := attributes["disabled"]; name == "" || disabled {
			continue
		}
		switch kind {
		case "checkbox", "radio":
			if kind == "radio" {
				radios[name] = true
			}
			if _, on := attributes["checked"]; on {
				form.Add(name, value)
				checked[name+":"+value] = true
			}
		case "submit", "button":
		default:
			form.Set(name, value)
		}
	}
	for _, drop := range oauthPageSelect.FindAllStringSubmatch(page, -1) {
		if !strings.Contains(drop[2], "disabled") && form.Get(drop[1]) == "" {
			if option := oauthPageOption.FindStringSubmatch(drop[3]); option != nil {
				attributes := map[string]string{}
				for _, attribute := range oauthTagAttributes.FindAllStringSubmatch(option[1], -1) {
					attributes[attribute[1]] = attribute[2]
				}
				if _, disabled := attributes["disabled"]; !disabled {
					form.Set(drop[1], attributes["value"])
				}
			}
		}
	}
	for name, value := range edits {
		if value == "" {
			form.Del(name)
			continue
		}
		if strings.HasPrefix(name, "check:") {
			name = strings.TrimPrefix(name, "check:")
			if radios[name] {
				form.Del(name)
			}
			if !checked[name+":"+value] {
				form.Add(name, value)
			}
			continue
		}
		form.Set(name, value)
	}
	return form
}

func (b *oauthBrowser) code(w *httptest.ResponseRecorder) string {
	b.t.Helper()
	if w.Code != http.StatusFound {
		b.t.Fatalf("the screen did not redirect with a code: HTTP %d %s", w.Code, firstLines(w.Body.String(), 300))
	}
	location, err := url.Parse(w.Header().Get("Location"))
	if err != nil || location.Query().Get("code") == "" {
		b.t.Fatalf("redirect without a code: %v %q", err, w.Header().Get("Location"))
	}
	return location.Query().Get("code")
}

func firstLines(body string, limit int) string {
	body = strings.Join(strings.Fields(body), " ")
	if len(body) > limit {
		return body[:limit]
	}
	return body
}

// The owner's order, on a new connection and on a reconnect: password, then
// the rights screen with the current rights and a way to change them, then
// the redirect — and the OAuth token exchange works.
func TestOAuthConsentFlowPasswordRightsRedirect(t *testing.T) {
	const origin = "https://hub.example"
	const redirect = "https://app.example/callback"
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: "pw", OAuthClientSecret: "secret", PublicOrigin: origin, MCPResource: origin})
	b := newOAuthBrowser(t, s.Handler(), origin)
	registrationRequest := httptest.NewRequest(http.MethodPost, origin+"/register", strings.NewReader(`{"redirect_uris":["`+redirect+`"],"client_name":"Claude QA","role":"owner"}`))
	registrationRequest.Header.Set("Content-Type", "application/json")
	registration := b.send(registrationRequest)
	var registered map[string]any
	if registration.Code != http.StatusCreated || json.Unmarshal(registration.Body.Bytes(), &registered) != nil {
		t.Fatalf("dynamic registration failed: HTTP %d", registration.Code)
	}
	clientID := firstString(registered, "client_id")
	verifier := strings.Repeat("a", 43)
	authorize := "/oauth/authorize?" + url.Values{
		"client_id": {clientID}, "redirect_uri": {redirect}, "resource": {origin}, "scope": {"gptadmin.read gptadmin.exec"},
		"state": {"state-1"}, "code_challenge": {pkceChallenge(verifier)}, "code_challenge_method": {"S256"},
	}.Encode()
	tokenRequest := func(form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, origin+"/oauth/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return b.send(r)
	}
	// exchange trades the code for tokens and returns the refresh token.
	var access string
	exchange := func(code string) (int, string) {
		t.Helper()
		w := tokenRequest(url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "redirect_uri": {redirect},
			"resource": {origin}, "code": {code}, "code_verifier": {verifier}})
		var answer struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		json.Unmarshal(w.Body.Bytes(), &answer)
		access = answer.AccessToken
		return w.Code, answer.RefreshToken
	}
	refreshWorks := func(refreshToken string) bool {
		return tokenRequest(url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {refreshToken}, "resource": {origin}}).Code == http.StatusOK
	}
	rightsScreen := func() string {
		t.Helper()
		page := b.get(authorize)
		if page.Code != http.StatusOK {
			t.Fatalf("rights screen: HTTP %d", page.Code)
		}
		return page.Body.String()
	}

	// 1. New connection: the first screen is the password and nothing else.
	password := b.get(authorize).Body.String()
	if !strings.Contains(password, `name="password"`) || strings.Contains(password, `name="consent"`) || strings.Contains(password, `name="reconnect_action"`) {
		t.Fatal("the first screen is not the password form")
	}
	if refused := b.submit(password, map[string]string{"password": "wrong"}); refused.Code != http.StatusUnauthorized || !strings.Contains(refused.Body.String(), "Неверный пароль") {
		t.Fatalf("a wrong password was not explained on the password screen: HTTP %d", refused.Code)
	}
	if len(b.jar) != 0 {
		t.Fatal("a wrong password started a session")
	}
	foreign := httptest.NewRequest(http.MethodPost, origin+"/oauth/authorize", strings.NewReader(oauthPageForm(password, map[string]string{"password": "pw"}).Encode()))
	foreign.Header.Set("Origin", "https://app.example")
	if w := b.send(foreign); w.Code != http.StatusForbidden || len(b.jar) != 0 {
		t.Fatalf("a foreign page logged the owner in: HTTP %d", w.Code)
	}
	if step := b.submit(password, map[string]string{"password": "pw"}); step.Code != http.StatusSeeOther || len(b.jar) != 1 {
		t.Fatalf("the password did not continue to the rights screen: HTTP %d", step.Code)
	}

	// 2. Rights screen of the new connection: no password, the owner decides,
	// the default confirmation ends in the redirect.
	rights := rightsScreen()
	if strings.Contains(rights, `type="password"`) || !strings.Contains(rights, `name="consent"`) ||
		!strings.Contains(rights, "Права нового подключения") || !strings.Contains(rights, `name="customize_access"`) {
		t.Fatal("a new connection has no rights screen")
	}
	if !strings.Contains(rights, "Claude QA") || !strings.Contains(rights, "Что сделать") || !strings.Contains(rights, "Полный доступ владельца") {
		t.Fatal("v5 first consent is missing its application or choices")
	}
	status, firstRefresh := exchange(b.code(b.submit(rights, nil)))
	if status != http.StatusOK || firstRefresh == "" {
		t.Fatalf("token exchange after the rights screen failed: HTTP %d", status)
	}

	// 3. Reconnect: the session is open, so the rights screen comes first. It
	// shows the current rights and three choices; "keep" ends in the redirect
	// directly — no review page, no second password.
	grant, ok := s.oauthRefreshTokenRecord(firstRefresh, clientID, origin)
	if !ok || grant.OAuthBindingID == "" {
		t.Fatal("missing connection")
	}
	connection := grant.OAuthBindingID
	authorize += "&connection_id=" + connection
	again := rightsScreen()
	for _, wanted := range []string{"Сейчас у этого подключения", "Что сделать", `name="reconnect_choice" value="keep" checked`, `name="reconnect_choice" value="profile"`,
		`name="reconnect_choice" value="custom"`} {
		if !strings.Contains(again, wanted) {
			t.Fatalf("the reconnect rights screen lacks %s", wanted)
		}
	}
	for _, unwanted := range []string{`type="password"`, "Проверить права", "Пароль владельца"} {
		if strings.Contains(again, unwanted) {
			t.Fatalf("the reconnect rights screen still asks for %s", unwanted)
		}
	}
	// The default submission of the screen keeps the current rights; the
	// fields of the folded tree ride along and the explicit choice ignores them.
	if got := oauthPageForm(again, nil).Get("reconnect_choice"); got != "keep" {
		t.Fatalf("the default choice of the reconnect screen is %q", got)
	}
	if status, second := exchange(b.code(b.submit(again, nil))); status != http.StatusOK || second == "" || second == firstRefresh {
		t.Fatalf("reconnect token exchange failed: HTTP %d", status)
	}

	// Live 2026-12-12: a connection with an administrator-assigned profile
	// showed one profile and no way to set rights by hand. The signed-in owner
	// sees every usable profile and the manual block, and the fleet
	// acknowledgement is asked only for a fleet-wide profile.
	if _, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profiles["assigned"] = AccessProfile{ID: "assigned", Name: "Назначен", Version: 1, AccessMode: accessModeReadonly}
		profiles["fleet"] = AccessProfile{ID: "fleet", Name: "Весь флот", Version: 1, AccessMode: accessModeFull, ApprovalMode: approvalModeUnrestricted, AllowedTargets: []string{"hub"}, AllowedTools: []string{"ro", "discover", "schema", "job", "exec"}, TargetIdentities: map[string]string{}, ApprovedFleet: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	assigned := s.oauthClients[connection]
	assigned.ProfileID = "assigned"
	s.oauthClients[connection] = assigned
	s.mu.Unlock()
	ownerView := rightsScreen()
	fullURL := authorize
	for _, target := range []string{fullURL, strings.Split(fullURL, "&connection_id=")[0]} {
		authorize = strings.Replace(target, "gptadmin.read+gptadmin.exec", "gptadmin.read", 1)
		if strings.Contains(rightsScreen(), "Полный доступ владельца доступен первым") {
			t.Error("read-only consent advertises unavailable owner access")
		}
	}
	authorize = fullURL
	for _, wanted := range []string{"После подтверждения вы вернётесь в приложение", "Полный доступ владельца доступен первым", `class="profile-select"`} {
		if !strings.Contains(ownerView, wanted) {
			t.Fatalf("missing v5 consent detail %q", wanted)
		}
	}
	if strings.Contains(ownerView, `name="rights_name"`) {
		t.Fatal("manual rights should not ask for a profile name")
	}
	for _, wanted := range []string{`value="fleet" data-fleet="true"`, `name="reconnect_choice" value="custom"`, `name="customize_access"`} {
		if !strings.Contains(ownerView, wanted) {
			t.Fatalf("the owner cannot choose %s on an assigned connection", wanted)
		}
	}
	if !regexp.MustCompile(`<div id="reconnect-fleet"[^>]*hidden`).MatchString(ownerView) {
		t.Fatal("the fleet acknowledgement is asked before a fleet-wide profile is chosen")
	}
	if fleet := regexp.MustCompile(`<div id="reconnect-fleet"[^>]*>(.*?)</div>`).FindStringSubmatch(ownerView); len(fleet) != 2 || !strings.Contains(fleet[1], `name="reconnect_fleet_ack"`) {
		t.Fatal("the fleet acknowledgement checkbox is missing")
	}
	// The ready-made "full owner access" entry is first and explains itself;
	// it covers new machines too, so it asks for the same acknowledgement.
	first := regexp.MustCompile(`<select id="reconnect-profile-select"[^>]*><option value="">[^<]*</option><option value="([^"]+)"`).FindStringSubmatch(ownerView)
	if len(first) != 2 || first[1] != oauthReconnectOwner || !strings.Contains(ownerView, "Полный доступ владельца") || !strings.Contains(ownerView, "все машины флота, включая новые") {
		t.Fatal("full owner access is not the first ready-made entry")
	}
	if !strings.Contains(ownerView, `data-profile="assigned"`) {
		t.Fatal("the chosen profile has no plain-language description")
	}
	// A fleet-wide profile needs the acknowledgement; with it the choice applies.
	if refused := b.submit(ownerView, map[string]string{"check:reconnect_choice": "profile", "reconnect_profile": "fleet"}); refused.Code != http.StatusOK || !strings.Contains(refused.Body.String(), "всему флоту") {
		t.Fatalf("a fleet-wide profile was applied without the acknowledgement: HTTP %d", refused.Code)
	}
	if status, _ := exchange(b.code(b.submit(ownerView, map[string]string{"check:reconnect_choice": "profile", "reconnect_profile": "fleet", "check:reconnect_fleet_ack": "on"}))); status != http.StatusOK {
		t.Fatalf("the fleet-wide profile choice broke the token exchange: HTTP %d", status)
	}
	// The full owner access entry gives the connection the owner role and no
	// profile, exactly like a fresh registration.
	if _, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profiles["owner-superuser"] = AccessProfile{ID: "owner-superuser", Name: "Personal", Version: 1, AccessMode: accessModeFull, ApprovalMode: approvalModeUnrestricted, AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.agents["shell:qa"] = &Agent{AgentID: "shell:qa", Kind: "virtual_shell", Status: "online", Transport: "heartbeat", Meta: map[string]any{"approved": true, "mcp_agents": []any{map[string]any{"ref": "PersonalQA", "enabled": true, "owner_profile_id": "owner-superuser", "transport": "streamable-http", "connection_instance": "qa", "connection_scopes_version": 1}}}}
	s.mu.Unlock()
	checkPersonal := func(bearer string, want bool) {
		t.Helper()
		if bearer == "" {
			t.Fatal("missing access token")
		}
		w := oauthInventoryRequest(t, s, "POST", "/mcp", bearer, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "discover", "arguments": map[string]any{"query": "PersonalQA"}}})
		if strings.Contains(w.Body.String(), "mcp:shell:qa:PersonalQA") != want {
			t.Fatalf("personal discovery after reconnect: want=%v HTTP=%d", want, w.Code)
		}
	}
	previousAccess := access
	checkPersonal(previousAccess, false)
	ownerStep := b.submit(rightsScreen(), map[string]string{"check:reconnect_choice": "profile", "reconnect_profile": oauthReconnectOwner, "check:reconnect_fleet_ack": "on"})
	if note := regexp.MustCompile(`<p class="error" role="alert">([^<]*)</p>`).FindStringSubmatch(ownerStep.Body.String()); len(note) == 2 {
		t.Fatalf("the full owner access choice was refused: HTTP %d %s", ownerStep.Code, note[1])
	}
	if status, _ := exchange(b.code(ownerStep)); status != http.StatusOK {
		t.Fatalf("the full owner access choice broke the token exchange: HTTP %d", status)
	}
	s.mu.Lock()
	full := s.oauthClients[connection]
	s.mu.Unlock()
	if full.Role != "owner" || full.ProfileID != "" || full.Delegate != nil {
		t.Fatalf("full owner access was not applied: role=%q profile=%q", full.Role, full.ProfileID)
	}

	ownerAccess := access
	checkPersonal(ownerAccess, true)
	checkPersonal(previousAccess, true)
	verifyPersonalRootCall(t, s, previousAccess, ownerAccess)
	// 4. Change the rights to an approved profile from the same screen. An
	// empty choice is explained on the screen and is on record: the failed
	// reconnect of 2026-12-11 left nothing to read back.
	if _, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profiles["reader"] = AccessProfile{ID: "reader", Name: "Только чтение", Version: 1, AccessMode: accessModeReadonly}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refused := b.submit(rightsScreen(), map[string]string{"check:reconnect_choice": "profile"})
	if refused.Code != http.StatusOK || refused.Header().Get("Location") != "" || !strings.Contains(refused.Body.String(), "Выберите профиль") {
		t.Fatalf("an empty profile choice was not explained on the rights screen: HTTP %d", refused.Code)
	}
	denied := false
	s.mu.Lock()
	for _, event := range s.audit {
		if event.Name == "oauth_authorize_denied" && event.Fields["reason"] == "choose one approved profile or custom permissions" {
			denied = true
		}
	}
	s.mu.Unlock()
	if !denied {
		t.Fatal("the refused confirmation is not audited")
	}
	picked := b.submit(rightsScreen(), map[string]string{"check:reconnect_choice": "profile", "reconnect_profile": "reader"})
	if status, _ := exchange(b.code(picked)); status != http.StatusOK {
		t.Fatalf("the profile choice broke the token exchange: HTTP %d", status)
	}
	s.mu.Lock()
	bound, role := s.oauthClients[connection].ProfileID, s.oauthClients[connection].Role
	s.mu.Unlock()
	if bound != "reader" || role != "client" {
		t.Fatalf("the profile choice was not applied: profile=%q role=%q", bound, role)
	}

	checkPersonal(ownerAccess, false)
	checkPersonal(access, false)
	// A sibling with the same callback must survive the selected reconnect.
	extra, _, err := s.issueOAuthRefreshGrant(clientID, origin, "gptadmin.exec gptadmin.read", redirect, nil)
	if err != nil {
		t.Fatal(err)
	}
	status, token := exchange(b.code(b.submit(rightsScreen(), nil)))
	if status != http.StatusOK || !refreshWorks(token) {
		t.Fatalf("reconnect with two active grants failed: HTTP %d", status)
	}
	if refreshWorks(firstRefresh) || !refreshWorks(extra) {
		t.Fatal("reconnect did not isolate the selected grant")
	}
}

// oauthProfileSummary is pure: the lines of one profile, table-driven, no I/O.
func TestOAuthProfileSummaryIsPlainLanguage(t *testing.T) {
	agents := map[string]Agent{
		"shell:node-44": {Name: "node-44"}, "file:node-44": {Name: "node-44"},
		"shell:node-100": {Name: "node-100"}, "file:node-100": {Name: "node-100"},
	}
	full := AccessProfile{ID: "p", Version: 1, AccessMode: accessModeFull, ApprovalMode: approvalModeUnrestricted,
		AllowedTargets: []string{"hub", "shell:node-44", "file:node-44", "shell:node-100", "file:node-100"},
		AllowedTools:   []string{"ro", "shell_exec", "file_editor", "access_clients"}}
	reader := full
	reader.AccessMode = accessModeReadonly
	reader.AllowedTools = []string{"ro", "file_editor"}
	reader.AllowedTargets = []string{"hub", "shell:node-44", "file:node-44"}
	fleet := full
	fleet.ApprovedFleet, fleet.AllowedTargets, fleet.AllowedTools = true, []string{"hub"}, []string{"ro"}
	hubOnly := AccessProfile{ID: "h", Version: 1, AccessMode: accessModeReadonly, AllowedTools: []string{"ro"}, AllowedTargets: []string{"hub"}}
	for _, tc := range []struct {
		name    string
		profile AccessProfile
		want    oauthRightsSummary
	}{
		{"full on two machines", full, oauthRightsSummary{"запускать", "читать и изменять", "node-44, node-100", "управляет", false}},
		{"read only on one machine", reader, oauthRightsSummary{"не запускать", "только читать", "node-44", "не управляет", false}},
		{"fleet wide without commands", fleet, oauthRightsSummary{"не запускать", "нет доступа", "все машины флота, включая новые", "не управляет", true}},
		{"hub only", hubOnly, oauthRightsSummary{"не запускать", "нет доступа", "без доступа к машинам", "не управляет", false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := oauthProfileSummary(tc.profile, agents); got != tc.want {
				t.Fatalf("summary = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The rights tree as the owner drives it on the real screens (2026-12-12):
// a new connection starts with full access; the owner then limits it with
// the tree — the rule for every machine, a separate rule for one machine —
// and finally changes the profile instead of creating another one.
func TestOAuthRightsTreeFromTheScreen(t *testing.T) {
	const origin = "https://hub.example"
	const redirect = "https://app.example/callback"
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: "pw", OAuthClientSecret: "secret", PublicOrigin: origin, MCPResource: origin})
	for target, agent := range treeMachines() {
		copied := agent
		s.agents[target] = &copied
	}
	agents := targetAgentMap(s.publicAgentsLocked(nil))
	macIdentity := oauthMachineIdentity("shell:mac", agents)
	b := newOAuthBrowser(t, s.Handler(), origin)
	registrationRequest := httptest.NewRequest(http.MethodPost, origin+"/register", strings.NewReader(`{"redirect_uris":["`+redirect+`"],"role":"owner"}`))
	registrationRequest.Header.Set("Content-Type", "application/json")
	var registered map[string]any
	if registration := b.send(registrationRequest); registration.Code != http.StatusCreated || json.Unmarshal(registration.Body.Bytes(), &registered) != nil {
		t.Fatal("dynamic registration failed")
	}
	clientID := firstString(registered, "client_id")
	verifier := strings.Repeat("b", 43)
	authorize := "/oauth/authorize?" + url.Values{
		"client_id": {clientID}, "redirect_uri": {redirect}, "resource": {origin}, "scope": {"gptadmin.read gptadmin.exec"},
		"state": {"tree"}, "code_challenge": {pkceChallenge(verifier)}, "code_challenge_method": {"S256"},
	}.Encode()
	var connection string
	exchange := func(code string) string {
		r := httptest.NewRequest(http.MethodPost, origin+"/oauth/token", strings.NewReader(url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID},
			"redirect_uri": {redirect}, "resource": {origin}, "code": {code}, "code_verifier": {verifier}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		answer := b.send(r)
		if answer.Code != http.StatusOK {
			return fmt.Sprintf("HTTP %d %s", answer.Code, firstLines(answer.Body.String(), 300))
		}
		if connection == "" {
			connection = firstString(decodeJWTClaimsUnverified(firstString(decodeJSONObject(t, answer.Body.String()), "access_token")), "oauth_binding_id")
			authorize += "&connection_id=" + connection
		}
		return ""
	}
	rightsScreen := func() string {
		page := b.get(authorize)
		if page.Code != http.StatusOK {
			t.Fatalf("rights screen: HTTP %d", page.Code)
		}
		return page.Body.String()
	}
	connected := func(page string, edits map[string]string) {
		t.Helper()
		answer := b.submit(page, edits)
		if answer.Code != http.StatusFound {
			note := regexp.MustCompile(`<p class="error" role="alert">([^<]*)</p>`).FindStringSubmatch(answer.Body.String())
			lastReason := ""
			s.mu.Lock()
			for _, event := range s.audit {
				if event.Name == "oauth_authorize_denied" {
					lastReason, _ = event.Fields["reason"].(string)
				}
			}
			s.mu.Unlock()
			t.Fatalf("the rights tree was not accepted: HTTP %d note=%q reason=%q", answer.Code, strings.Join([]string{func() string {
				if len(note) == 2 {
					return note[1]
				}
				return ""
			}()}, ""), lastReason)
		}
		if failure := exchange(b.code(answer)); failure != "" {
			s.mu.Lock()
			lastReason := ""
			for _, event := range s.audit {
				if event.Name == "oauth_authorize_denied" {
					lastReason, _ = event.Fields["reason"].(string)
				}
			}
			s.mu.Unlock()
			t.Fatalf("token exchange after the rights tree failed (save=%q name=%q): %s [%s]", edits["rights_save"], edits["rights_name"], failure, lastReason)
		}
	}
	boundProfile := func() (AccessProfile, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		client := s.oauthClients[connection]
		profile, bound := s.accessProfiles[client.ProfileID]
		return profile, bound && client.ProfileID != ""
	}

	if step := b.submit(b.get(authorize).Body.String(), map[string]string{"password": "pw"}); step.Code != http.StatusSeeOther {
		t.Fatalf("password screen: HTTP %d", step.Code)
	}
	// 1. A new connection shows the tree, folded, and starts unrestricted.
	first := rightsScreen()
	for _, wanted := range []string{`id="rights-tree"`, `name="rights_commands"`, `name="rights_new_machines"`, `id="rights-machines"`, `data-name="node-44"`, `data-name="mac"`, `name="rights_save" value="new"`} {
		if !strings.Contains(first, wanted) {
			t.Fatalf("the new-connection screen lacks %s", wanted)
		}
	}
	connected(first, nil)
	if profile, bound := boundProfile(); bound || profile.ID != "" {
		t.Fatal("a connection without a restriction got a profile")
	}

	// 2. The rule for every machine becomes a new profile of the connection.
	second := rightsScreen()
	connected(second, map[string]string{"check:reconnect_choice": "custom", "rights_name": "Дерево", "check:rights_manage": "on"})
	tree, bound := boundProfile()
	if !bound || tree.Name != "Дерево" || !strings.HasPrefix(tree.ID, "oauth-") || tree.AccessMode != accessModeFull {
		t.Fatalf("the tree did not become the profile of the connection: %+v", tree)
	}
	if lines := oauthProfileMachineRights(tree, agents); len(lines) != 3 || !strings.Contains(lines[2].Rule, "команды: запуск") {
		t.Fatalf("every machine must follow the rule: %+v", lines)
	}
	if !oauthProfileAllows(tree, "shell:node-44", "access_clients") && !oauthProfileAllows(tree, "hub", "access_clients") {
		t.Fatal("the connection cannot manage other connections")
	}

	// 3. One machine gets its own rule; the others keep the rule of the tree.
	third := rightsScreen()
	connected(third, map[string]string{"check:reconnect_choice": "custom", "rights_name": "Дерево с Mac", "check:own_" + macIdentity: "on",
		"check:m_" + macIdentity + "_commands": "off", "check:m_" + macIdentity + "_files": oauthFilesRead, "check:m_" + macIdentity + "_where": "folders",
		"m_" + macIdentity + "_folders": "/Users/user/Documents"})

	separate, _ := boundProfile()
	lines := oauthProfileMachineRights(separate, agents)
	macLine, serverLine := "", ""
	for _, line := range lines {
		if line.Name == "mac" {
			macLine = line.Rule
		}
		if line.Name == "node-44" {
			serverLine = line.Rule
		}
	}
	if !strings.Contains(macLine, "команды: нет") || !strings.Contains(macLine, "файлы: только читать") || !strings.Contains(macLine, "/Users/user/Documents") ||
		!strings.Contains(serverLine, "команды: запуск") || !strings.Contains(serverLine, "читать и изменять") {
		t.Fatalf("the separate rule of the Mac was not applied: mac=%q server=%q", macLine, serverLine)
	}

	// 4. A changed connection gets a new profile; siblings keep the old one.
	fourth := rightsScreen()
	connected(fourth, map[string]string{"check:reconnect_choice": "custom", "rights_name": "Отдельное чтение",
		"check:rights_commands": "off", "check:rights_files": oauthFilesRead, "check:m_" + macIdentity + "_commands": "off", "check:m_" + macIdentity + "_files": oauthFilesRead})
	changed, bound := boundProfile()
	if !bound || changed.ID == separate.ID || changed.AccessMode != accessModeReadonly {
		t.Fatalf("a separate profile was not created: %+v", changed)
	}
	s.mu.Lock()
	unchanged := s.accessProfiles[separate.ID]
	s.mu.Unlock()
	if unchanged.Version != separate.Version || !oauthProfileAllows(unchanged, "shell:node-44", "shell_exec") {
		t.Fatal("the original shared profile changed")
	}
	if oauthProfileAllows(changed, "shell:node-44", "shell_exec") {
		t.Fatal("commands survived a reading-only tree")
	}
}
