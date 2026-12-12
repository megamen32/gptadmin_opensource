package hub

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestOAuthAuthorizeAcceptsAdminSessionConsent(t *testing.T) {
	s := New(Config{CtlToken: "ctl", AdminPassword: "pw", OAuthClientSecret: "oauth-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	q := url.Values{"response_type": {"code"}, "client_id": {"chatgpt-actions"}, "redirect_uri": {"https://chat.openai.com/aip/g-123/oauth/callback"}, "resource": {"https://hub.example"}, "scope": {"gptadmin.read"}, "state": {"st"}}
	registerOAuthFixture(s, q)
	cookie := &http.Cookie{Name: adminSessionCookieName, Value: s.signAdminSession(time.Now().Add(time.Hour))}

	get := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil)
	get.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, get)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `type="password"`) || !strings.Contains(rec.Body.String(), `name="consent"`) {
		t.Fatalf("signed-in admin must get a one-click consent: %d %s", rec.Code, rec.Body.String())
	}

	post := func(form url.Values, withCookie bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if withCookie {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	form := url.Values{}
	for k, v := range q {
		form[k] = v
	}
	form.Set("consent", s.oauthConsentToken(q))
	if w := post(form, true); w.Code != http.StatusFound || !strings.Contains(w.Header().Get("Location"), "code=") {
		t.Fatalf("session consent refused: %d %s", w.Code, w.Body.String())
	}
	if w := post(form, false); w.Code != http.StatusForbidden {
		t.Fatalf("consent without the session cookie must be refused: %d", w.Code)
	}
	tampered := url.Values{}
	for k, v := range form {
		tampered[k] = v
	}
	tampered.Set("redirect_uri", "https://chat.openai.com/aip/g-999/oauth/callback")
	if w := post(tampered, true); w.Code != http.StatusForbidden {
		t.Fatalf("consent token must bind the redirect: %d", w.Code)
	}
}
