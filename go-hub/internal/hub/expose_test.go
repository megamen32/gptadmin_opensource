package hub

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func exposeFixture(t *testing.T) (*Server, *httptest.Server, int) {
	t.Helper()
	t.Setenv("GPTADMIN_EXPOSE_BASE_DOMAIN", "x.test")
	t.Setenv("HUB_PUBLIC_URL", "https://hub.test")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen-Cookie", r.Header.Get("Cookie"))
		w.Header().Set("X-Seen-Host", r.Host)
		_, _ = w.Write([]byte("backend " + r.URL.RequestURI()))
	}))
	t.Cleanup(backend.Close)
	u, _ := url.Parse(backend.URL)
	port, _ := strconv.Atoi(u.Port())
	s := &Server{}
	s.cfg.AdminPassword = "fixture"
	s.exposures.path = filepath.Join(t.TempDir(), "exposures.json")
	s.localExecutors = map[string]map[string]string{"shell:n1": {"server_id": "n1"}}
	return s, backend, port
}

func exposeCreate(t *testing.T, s *Server, port int, args map[string]any) map[string]any {
	t.Helper()
	args["action"], args["target"], args["port"] = "create", "n1", port
	r := httptest.NewRequest("POST", "https://hub.test/mcp", nil)
	out, status := s.exposeForRequest(r, args)
	if status != http.StatusOK {
		t.Fatalf("create failed %d %v", status, out)
	}
	return out
}

func exposeDo(s *Server, rawurl string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", rawurl, nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	s.withExposeIngress(http.NotFoundHandler()).ServeHTTP(w, r)
	return w
}

func TestExposePrivateLoginFlowAndRevoke(t *testing.T) {
	s, _, port := exposeFixture(t)
	out := exposeCreate(t, s, port, map[string]any{})
	link, id := out["url"].(string), out["id"].(string)
	if !strings.HasPrefix(link, "https://"+strconv.Itoa(port)+"-n1-"+id+".x.test/") || out["private"] != true {
		t.Fatalf("unexpected receipt %v", out)
	}
	// Anonymous viewer is sent to the Hub origin, never reaching the service.
	w := exposeDo(s, link+"app?x=1")
	if w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), "https://hub.test"+exposeAuthPath+"?id="+id) {
		t.Fatalf("anonymous viewer not redirected: %d %v", w.Code, w.Header())
	}
	// Hub side requires the signed admin login.
	auth := httptest.NewRequest("GET", w.Header().Get("Location"), nil)
	aw := httptest.NewRecorder()
	s.exposeAuthHTTP(aw, auth)
	if !strings.HasPrefix(aw.Header().Get("Location"), "/admin/login?next=") {
		t.Fatalf("hub did not demand login: %v", aw.Header())
	}
	// Exercise the real password form rather than minting an admin cookie in
	// the test. The next parameter must survive both the form and the POST.
	loginURL, err := url.Parse("https://hub.test" + aw.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"password": {"fixture"}, "next": {loginURL.Query().Get("next")}}
	post := httptest.NewRequest(http.MethodPost, "https://hub.test/admin/login", strings.NewReader(form.Encode()))
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	pw := httptest.NewRecorder()
	s.adminLogin(pw, post)
	adminCookies := pw.Result().Cookies()
	if pw.Code != http.StatusFound || pw.Header().Get("Location") != auth.URL.RequestURI() || len(adminCookies) != 1 || adminCookies[0].Name != adminSessionCookieName {
		t.Fatalf("admin login did not preserve exposure continuation: status=%d location=%q", pw.Code, pw.Header().Get("Location"))
	}
	auth.AddCookie(adminCookies[0])
	aw = httptest.NewRecorder()
	s.exposeAuthHTTP(aw, auth)
	login := aw.Header().Get("Location")
	if !strings.Contains(login, exposeLoginPath+"?code=") {
		t.Fatalf("no login redirect: %q", login)
	}
	lw := exposeDo(s, login)
	cookies := lw.Result().Cookies()
	if lw.Code != http.StatusFound || len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].Expires.IsZero() || lw.Header().Get("Location") != "/app?x=1" {
		t.Fatalf("login did not set persistent cookie: %d %v", lw.Code, lw.Header())
	}
	if replay := exposeDo(s, login); replay.Code != http.StatusForbidden {
		t.Fatalf("one-time code reused: %d", replay.Code)
	}
	// With the cookie the service answers and never sees Hub credentials.
	ok := exposeDo(s, link+"app?x=1", cookies[0], &http.Cookie{Name: adminSessionCookieName, Value: "leak"}, &http.Cookie{Name: "app", Value: "keep"})
	if ok.Code != 200 || ok.Body.String() != "backend /app?x=1" || ok.Header().Get("X-Seen-Cookie") != "app=keep" {
		t.Fatalf("proxy failed: %d %q %v", ok.Code, ok.Body.String(), ok.Header())
	}
	// A cookie for another exposure does not open this one.
	other := exposeCreate(t, s, port, map[string]any{})
	if w := exposeDo(s, other["url"].(string), cookies[0]); w.Code != http.StatusFound {
		t.Fatalf("cookie crossed exposures: %d", w.Code)
	}
	// Revoke is idempotent and closes the URL immediately.
	rv := httptest.NewRequest("POST", "https://hub.test/mcp", nil)
	for i := 0; i < 2; i++ {
		if res, status := s.exposeForRequest(rv, map[string]any{"action": "revoke", "id": id}); status != 200 || res["status"] != "revoked" {
			t.Fatalf("revoke %d failed: %v", i, res)
		}
	}
	if w := exposeDo(s, link, cookies[0]); w.Code != http.StatusNotFound {
		t.Fatalf("revoked exposure still open: %d", w.Code)
	}
}

func TestExposePublicExpiryAndHostRules(t *testing.T) {
	s, _, port := exposeFixture(t)
	out := exposeCreate(t, s, port, map[string]any{"private": false, "ttl_seconds": 60})
	link := out["url"].(string)
	if w := exposeDo(s, link+"p"); w.Code != 200 || w.Body.String() != "backend /p" {
		t.Fatalf("public exposure not open: %d", w.Code)
	}
	// Unknown ids, foreign hosts and the bare base domain fall through to the Hub.
	for _, h := range []string{"https://hub.test/", "https://x.test/", "https://a.b.x.test/", "https://1-n1-nope.x.test/"} {
		if w := exposeDo(s, h); w.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", h, w.Code)
		}
	}
	// Expired exposures answer 410.
	if err := s.exposures.update(func(st *exposeState) error {
		g := st.Grants[out["id"].(string)]
		g.Expires = time.Now().Add(-time.Second).Unix()
		st.Grants[g.ID] = g
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if w := exposeDo(s, link); w.Code != http.StatusGone {
		t.Fatalf("expired exposure: %d", w.Code)
	}
	if _, status := s.exposeForRequest(httptest.NewRequest("POST", "https://hub.test/mcp", nil), map[string]any{"action": "create", "target": "n1", "port": 0}); status != 400 {
		t.Fatalf("bad port accepted: %d", status)
	}
}

func TestExposeHostIDOnlyMatchesExposureLabels(t *testing.T) {
	t.Setenv("GPTADMIN_EXPOSE_BASE_DOMAIN", "x.test")
	for host, want := range map[string]bool{
		"18951-stage-100-yuigqub5gvwq.x.test": true,
		"3000-n1-abcdefghij23.x.test:443":     true,
		"expose-stage.x.test":                 false,
		"browser88-preview.x.test":            false,
		"3000-n1-short.x.test":                false,
		"3000-n1-ABCDEFGHIJ23.x.test":         true,
		"a.3000-n1-abcdefghij23.x.test":       false,
		"3000-n1-abcdefghij23.other.test":     false,
	} {
		if _, _, ok := exposeHostID(host); ok != want {
			t.Errorf("%s: got %v want %v", host, ok, want)
		}
	}
}
