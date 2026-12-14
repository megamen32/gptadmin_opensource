package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVaultRevealProof(t *testing.T) {
	s := newSecretTestServer(t)
	s.cfg.AdminPassword = "synthetic"
	s.cfg.OAuthClientSecret = "synthetic-key"
	add := func(name string) string {
		result := vaultAdmin(t, s, map[string]any{"action": "add", "visibility": "shared", "name": name, "value": "fixture-value", "confirm": true}, 200)
		for _, v := range sliceValue(result["items"]) {
			if firstString(mapValue(v), "name") == name {
				return firstString(mapValue(v), "secret_ref")
			}
		}
		t.Fatal("no reference")
		return ""
	}
	a, b := add("a"), add("b")
	cookie := &http.Cookie{Name: adminSessionCookieName, Value: s.signAdminSession(time.Now().Add(time.Hour))}
	var proof *http.Cookie
	call := func(action, ref, password string, owner bool, want int) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"action": action, "ref": ref, "password": password})
		r := httptest.NewRequest("POST", "https://hub.example/admin/api/secrets", strings.NewReader(string(body)))
		r.Header.Set("Origin", "https://hub.example")
		r.Header.Set("Content-Type", "application/json")
		if owner {
			r.AddCookie(cookie)
		}
		if proof != nil {
			r.AddCookie(proof)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "fixture-value") != (action == "reveal" && want == 200) {
			t.Fatalf("%s: %d want %d", action, w.Code, want)
		}
		for _, c := range w.Result().Cookies() {
			if c.Name == webAuthnSessionCookie {
				proof = c
			}
		}
	}
	call("reveal_begin", a, "", false, 403)
	call("reveal", a, "synthetic", true, 403)
	call("reveal_begin", a, "", true, 200)
	call("reveal", b, "synthetic", true, 403)
	call("reveal", a, "synthetic", true, 403)
	call("reveal_begin", a, "", true, 200)
	call("reveal", a, "wrong", true, 403)
	call("reveal", a, "synthetic", true, 403)
	call("reveal_begin", a, "", true, 200)
	call("reveal", a, "synthetic", true, 200)
	call("reveal", a, "synthetic", true, 403)
	call("reveal_begin", a, "", true, 200)
	s.cfg.Now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	call("reveal", a, "synthetic", true, 403)
	s.cfg.Now = nil
	s.cfg.AdminPassword = ""
	call("reveal_begin", a, "", true, 403)
}
