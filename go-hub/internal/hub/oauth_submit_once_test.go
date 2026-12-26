package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

type oauthConsentFixture struct {
	*oauthBrowser
	server                             *Server
	client, password, rights, verifier string
}

const oauthFixtureOrigin, oauthFixtureRedirect = "https://hub.example", "https://app.example/callback"

// newOAuthConsentFixture registers an application and signs the owner in up to
// the rights screen.
func newOAuthConsentFixture(t *testing.T) *oauthConsentFixture {
	t.Helper()
	const origin, redirect = oauthFixtureOrigin, oauthFixtureRedirect
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: "pw", OAuthClientSecret: "secret", PublicOrigin: origin, MCPResource: origin})
	f := &oauthConsentFixture{oauthBrowser: newOAuthBrowser(t, s.Handler(), origin), server: s, verifier: strings.Repeat("a", 43)}
	register := httptest.NewRequest(http.MethodPost, origin+"/register", strings.NewReader(`{"redirect_uris":["`+redirect+`"],"client_name":"QA","role":"owner"}`))
	register.Header.Set("Content-Type", "application/json")
	f.client = firstString(decodeJSONObject(t, f.send(register).Body.String()), "client_id")
	authorize := "/oauth/authorize?" + url.Values{
		"client_id": {f.client}, "redirect_uri": {redirect}, "resource": {origin}, "scope": {"gptadmin.read gptadmin.exec"},
		"state": {"state-1"}, "code_challenge": {pkceChallenge(f.verifier)}, "code_challenge_method": {"S256"},
	}.Encode()
	f.password = f.get(authorize).Body.String()
	f.submit(f.password, map[string]string{"password": "pw"})
	f.rights = f.get(authorize).Body.String()
	if !strings.Contains(f.password, `name="password"`) || !strings.Contains(f.rights, `name="consent"`) {
		t.Fatal("expected the password screen and then the rights screen")
	}
	return f
}

func (f *oauthConsentFixture) exchange(code, verifier string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, oauthFixtureOrigin+"/oauth/token", strings.NewReader(url.Values{"grant_type": {"authorization_code"},
		"client_id": {f.client}, "redirect_uri": {oauthFixtureRedirect}, "resource": {oauthFixtureOrigin}, "code": {code}, "code_verifier": {verifier}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return f.send(r)
}

func TestOAuthSecondPressKeepsTheFirstConnection(t *testing.T) {
	f := newOAuthConsentFixture(t)
	first := f.submit(f.rights, nil)
	code := f.code(first)
	// The application has not used the code yet: the same answer again.
	if again := f.submit(f.rights, nil); again.Header().Get("Location") != first.Header().Get("Location") {
		t.Fatalf("a second press issued another answer: HTTP %d", again.Code)
	}
	if len(f.server.oauthCodes) != 1 {
		t.Fatalf("one form has %d codes", len(f.server.oauthCodes))
	}
	connected := f.exchange(code, f.verifier)
	var tokens struct {
		Refresh string `json:"refresh_token"`
	}
	if connected.Code != http.StatusOK || json.Unmarshal(connected.Body.Bytes(), &tokens) != nil {
		t.Fatalf("exchange: HTTP %d", connected.Code)
	}
	// The application is connected: a late press must not send it a spent state.
	late := f.submit(f.rights, nil)
	if late.Code != http.StatusOK || late.Header().Get("Location") != "" || !strings.Contains(late.Body.String(), "Подключение уже подтверждено") {
		t.Fatalf("a late press: HTTP %d, location %q", late.Code, late.Header().Get("Location"))
	}
	if len(f.server.oauthCodes) != 0 {
		t.Fatal("a late press issued a code")
	}
	refresh := httptest.NewRequest(http.MethodPost, oauthFixtureOrigin+"/oauth/token", strings.NewReader(url.Values{"grant_type": {"refresh_token"},
		"client_id": {f.client}, "refresh_token": {tokens.Refresh}, "resource": {oauthFixtureOrigin}}.Encode()))
	refresh.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if w := f.send(refresh); w.Code != http.StatusOK {
		t.Fatalf("the first connection stopped working: HTTP %d", w.Code)
	}
}

func TestOAuthSimultaneousPressesGetOneCode(t *testing.T) {
	f := newOAuthConsentFixture(t)
	body := oauthPageForm(f.rights, nil).Encode()
	// The cookie jar of the fixture is not made for parallel use.
	template := httptest.NewRequest(http.MethodPost, oauthFixtureOrigin+"/oauth/authorize", nil)
	for _, cookie := range f.jar {
		template.AddCookie(cookie)
	}
	locations := make([]string, 8)
	var wait sync.WaitGroup
	for i := range locations {
		wait.Add(1)
		go func() {
			defer wait.Done()
			r := httptest.NewRequest(http.MethodPost, oauthFixtureOrigin+"/oauth/authorize", strings.NewReader(body))
			r.Header = template.Header.Clone()
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", oauthFixtureOrigin)
			r.Header.Set("Accept", "text/html")
			w := httptest.NewRecorder()
			f.server.Handler().ServeHTTP(w, r)
			locations[i] = w.Header().Get("Location")
		}()
	}
	wait.Wait()
	for _, location := range locations {
		if location == "" || location != locations[0] {
			t.Fatalf("different answers to one form: %q", locations)
		}
	}
	if len(f.server.oauthCodes) != 1 {
		t.Fatalf("one form has %d codes", len(f.server.oauthCodes))
	}
}

func TestOAuthFormCanBeSentAgainAfterARealFailure(t *testing.T) {
	f := newOAuthConsentFixture(t)
	code := f.code(f.submit(f.rights, nil))
	if w := f.exchange(code, strings.Repeat("b", 43)); w.Code != http.StatusBadRequest {
		t.Fatalf("a wrong verifier: HTTP %d", w.Code)
	}
	next := f.code(f.submit(f.rights, nil))
	if next == code {
		t.Fatal("the spent code was handed out again")
	}
	if w := f.exchange(next, f.verifier); w.Code != http.StatusOK {
		t.Fatalf("the new attempt: HTTP %d %s", w.Code, w.Body.String())
	}
	// A refused form leaves nothing behind and works once it is corrected.
	f = newOAuthConsentFixture(t)
	refused := f.submit(f.rights, map[string]string{"connection_alias": strings.Repeat("x", 500)})
	if refused.Header().Get("Location") != "" || len(f.server.oauthSubmissions) != 0 {
		t.Fatalf("a refused form: HTTP %d, %d remembered", refused.Code, len(f.server.oauthSubmissions))
	}
	f.code(f.submit(f.rights, nil))
}

// The button is the first line of defence: it goes off after the form has left
// and comes back with the page.
func TestOAuthConsentScreensAreSentOnce(t *testing.T) {
	f := newOAuthConsentFixture(t)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for name, page := range map[string]string{"password": f.password, "rights": f.rights} {
		// The guard is the last script of the page, after the form it guards.
		at := strings.LastIndex(page, "<script>")
		if at < strings.LastIndex(page, "</form>") {
			t.Fatalf("%s: no guard after the form", name)
		}
		script, _, _ := strings.Cut(page[at+len("<script>"):], "</script>")
		out, err := exec.Command(node, "-e", `
const on = {}, listen = (event, call) => { on[event] = call };
const button = {disabled: false, textContent: 'Go'};
const form = {querySelector: () => button, addEventListener: listen};
globalThis.document = {querySelector: () => form}; globalThis.window = {addEventListener: listen};
`+script+`
const state = () => button.disabled + ':' + button.textContent, seen = [state()];
on.submit(); seen.push(state()); on.pageshow(); seen.push(state());
console.log(seen.join(' '));`).CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != "false:Go true:Подключаю… false:Go" {
			t.Errorf("%s: %v %s", name, err, got)
		}
	}
}
