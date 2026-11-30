package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAuthenticatedAdminCookie(t *testing.T) {
	s := &Server{}
	r := httptest.NewRequest("GET", "https://hub.example/", nil)
	if s.authenticatedAdminCookie(r) {
		t.Fatal("anonymous request accepted without login configuration")
	}
	s.cfg.AdminPassword = "fixture"
	if s.authenticatedAdminCookie(r) {
		t.Fatal("missing cookie accepted")
	}
	for _, tc := range []struct {
		name, value string
		allow       bool
	}{
		{"valid", s.signAdminSession(time.Now().Add(time.Minute)), true},
		{"expired", s.signAdminSession(time.Now().Add(-time.Minute)), false},
		{"invalid", "invalid", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := r.Clone(r.Context())
			req.AddCookie(&http.Cookie{Name: adminSessionCookieName, Value: tc.value})
			if s.authenticatedAdminCookie(req) != tc.allow {
				t.Fatal("unexpected session decision")
			}
		})
	}
}
