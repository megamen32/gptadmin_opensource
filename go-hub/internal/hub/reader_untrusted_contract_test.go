package hub

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// readertransport.UntrustedAddr is deliberately a non-IP, non-hostport value.
const readerUntrustedRemote = "reader-untrusted"

func TestReaderUntrustedCannotUseLocalAirlock(t *testing.T) {
	key := []byte("synthetic-reader-test-signing-key-only")
	file := filepath.Join(t.TempDir(), "fixture-key")
	if err := os.WriteFile(file, key, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GPTADMIN_AIRLOCK_UI_KEY_FILE", file)
	s := New(Config{})
	defer s.Close()
	r := httptest.NewRequest("GET", "https://gptadmin.airlock.bezrabotnyi.com/admin/", nil)
	claims := map[string]any{"app_id": "178f37c3-283d-48b9-82ef-03775e772438", "user_id": "fixture-user", "email": "fixture@example.invalid", "role": "admin", "host": "gptadmin.airlock.bezrabotnyi.com", "method": "GET", "uri": "/admin/", "expires": time.Now().Add(30 * time.Second).Unix()}
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(payload))
	r.Header.Set("X-GPTAdmin-Airlock-Identity", payload+"."+base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
	r.RemoteAddr = "127.0.0.1:1234"
	if _, ok := s.airlockUIIdentity(r); !ok {
		t.Fatal("direct local caller was rejected")
	}
	r.RemoteAddr = readerUntrustedRemote
	for _, forwarded := range []string{"", "127.0.0.1", "203.0.113.42"} {
		r.Header.Set("X-Forwarded-For", forwarded)
		r.Header.Set("X-Real-IP", forwarded)
		r.Header.Set("Forwarded", "for="+forwarded)
		if _, ok := s.airlockUIIdentity(r); ok {
			t.Fatal("proxied Reader gained local Airlock authority")
		}
	}
	if isLoopbackServiceHost(stripPort(readerUntrustedRemote)) {
		t.Fatal("Reader is considered loopback")
	}
	r = httptest.NewRequest("GET", "http://example.invalid"+localIngressReadinessPath, nil)
	r.RemoteAddr = readerUntrustedRemote
	w := httptest.NewRecorder()
	s.withLocalIngressReadiness(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })).ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("local readiness exposed: %d", w.Code)
	}
	r = httptest.NewRequest("GET", "http://example.invalid/browser-grepmesh/session", nil)
	r.RemoteAddr = readerUntrustedRemote
	r.Header.Set("X-Forwarded-For", "127.0.0.1")
	w = httptest.NewRecorder()
	s.browserGrepMeshEndpoint(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("local browser endpoint exposed: %d", w.Code)
	}
}

func TestReaderUntrustedSharesAuthFailureBudget(t *testing.T) {
	s := New(Config{CtlToken: "fixture-ctl", AdminPassword: "fixture-admin", AuthRateLimit: 2})
	defer s.Close()
	for i, forwarded := range []string{"127.0.0.1", "203.0.113.1", "203.0.113.2"} {
		r := httptest.NewRequest("GET", "/admin/api/overview", nil)
		r.RemoteAddr = readerUntrustedRemote
		r.Header.Set("X-Forwarded-For", forwarded)
		r.Header.Set("X-Real-IP", forwarded)
		r.Header.Set("Forwarded", "for="+forwarded)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		want := http.StatusUnauthorized
		if i == 2 {
			want = http.StatusTooManyRequests
		}
		if w.Code != want {
			t.Fatalf("Reader attempt %d status %d, want %d", i, w.Code, want)
		}
	}
	r := httptest.NewRequest("GET", "/admin/api/overview", nil)
	r.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("local caller shared Reader budget: %d", w.Code)
	}
	other := New(Config{CtlToken: "fixture-ctl", AdminPassword: "fixture-admin", AuthRateLimit: 2})
	defer other.Close()
	r = httptest.NewRequest("GET", "/admin/api/overview", nil)
	r.RemoteAddr = readerUntrustedRemote
	w = httptest.NewRecorder()
	other.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("separate installation shared Reader budget: %d", w.Code)
	}
}
