package managedreader

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUntrustedForwardingHeadersAreNotPassedToServer(t *testing.T) {
	r := httptest.NewRequest("GET", "http://example.invalid/", nil)
	for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP", "CF-Connecting-IP", "True-Client-IP"} {
		r.Header.Set(h, "fixture")
	}
	r.Header.Set("Authorization", "Bearer fixture")
	h := untrustedHeaders(http.HandlerFunc(func(w http.ResponseWriter, got *http.Request) {
		for _, key := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP", "CF-Connecting-IP", "True-Client-IP"} {
			if got.Header.Get(key) != "" {
				t.Errorf("forwarding header passed: %s", key)
			}
		}
		if got.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("authorization removed")
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), r)
	if r.Header.Get("X-Forwarded-For") == "" {
		t.Fatal("original request mutated")
	}
}
