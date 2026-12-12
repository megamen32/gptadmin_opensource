package hub

import (
	"encoding/json"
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
	registrationRequest := httptest.NewRequest(http.MethodPost, origin+"/register", strings.NewReader(`{"redirect_uris":["`+redirect+`"],"role":"owner"}`))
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
	exchange := func(code string) (int, string) {
		t.Helper()
		w := tokenRequest(url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "redirect_uri": {redirect},
			"resource": {origin}, "code": {code}, "code_verifier": {verifier}})
		var answer struct {
			RefreshToken string `json:"refresh_token"`
		}
		json.Unmarshal(w.Body.Bytes(), &answer)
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
	status, firstRefresh := exchange(b.code(b.submit(rights, nil)))
	if status != http.StatusOK || firstRefresh == "" {
		t.Fatalf("token exchange after the rights screen failed: HTTP %d", status)
	}

	// 3. Reconnect: the session is open, so the rights screen comes first. It
	// shows the current rights and three choices; "keep" ends in the redirect
	// directly — no review page, no second password.
	again := rightsScreen()
	for _, wanted := range []string{"Права переподключения", `name="reconnect_choice" value="keep" checked`, `name="reconnect_choice" value="profile"`,
		`name="reconnect_choice" value="custom"`, "Текущие права"} {
		if !strings.Contains(again, wanted) {
			t.Fatalf("the reconnect rights screen lacks %s", wanted)
		}
	}
	for _, unwanted := range []string{`type="password"`, "Проверить права", "Пароль владельца"} {
		if strings.Contains(again, unwanted) {
			t.Fatalf("the reconnect rights screen still asks for %s", unwanted)
		}
	}
	// The browser also sends the fields of the collapsed custom block; the
	// explicit "keep" choice ignores them.
	if strings.Contains(oauthPageForm(again, nil).Encode(), "customize_access") {
		t.Fatal("the collapsed custom block is submitted as chosen")
	}
	if status, second := exchange(b.code(b.submit(again, nil))); status != http.StatusOK || second == "" || second == firstRefresh {
		t.Fatalf("reconnect token exchange failed: HTTP %d", status)
	}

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
	bound, role := s.oauthClients[clientID].ProfileID, s.oauthClients[clientID].Role
	s.mu.Unlock()
	if bound != "reader" || role != "client" {
		t.Fatalf("the profile choice was not applied: profile=%q role=%q", bound, role)
	}

	// 5. Live 2026-12-11: the ChatGPT connector held two active refresh
	// grants; the confirmed reconnect must replace both instead of refusing
	// the exchange.
	extra, _, err := s.issueOAuthRefreshGrant(clientID, origin, "gptadmin.exec gptadmin.read", redirect, nil)
	if err != nil {
		t.Fatal(err)
	}
	status, token := exchange(b.code(b.submit(rightsScreen(), nil)))
	if status != http.StatusOK || !refreshWorks(token) {
		t.Fatalf("reconnect with two active grants failed: HTTP %d", status)
	}
	if refreshWorks(firstRefresh) || refreshWorks(extra) {
		t.Fatal("a superseded refresh grant stayed valid")
	}
}
