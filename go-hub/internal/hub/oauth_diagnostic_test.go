package hub

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOAuthSanitizedDiagnosticHTTPBoundary(t *testing.T) {
	const origin = "https://hub.example"
	const marker = "synthetic-untrusted-marker"
	s := New(Config{ConfigDir: t.TempDir(), PublicOrigin: origin, MCPResource: origin, OAuthClientSecret: "fixture-only-signing-key"})
	t.Cleanup(func() { _ = s.Close() })
	for _, tc := range []struct {
		name, method, path, form, response, classification string
		status                                             int
	}{
		{"token method", http.MethodGet, "/oauth/token", "", "{\"detail\":\"method not allowed\"}\n", "endpoint=token status=405 error=other", 405},
		{"token unsupported", http.MethodPost, "/oauth/token", "grant_type=" + marker, "{\"error\":\"unsupported_grant_type\"}\n", "endpoint=token status=400 error=unsupported_grant_type", 400},
		{"authorize method", http.MethodPut, "/oauth/authorize", "", "{\"detail\":\"method not allowed\"}\n", "endpoint=authorize status=405 error=other", 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			req := httptest.NewRequest(tc.method, origin+tc.path+"?synthetic="+marker, strings.NewReader(tc.form))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Authorization", "Bearer "+marker)
			req.Header.Set("User-Agent", marker)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			if w.Code != tc.status || w.Body.String() != tc.response {
				t.Fatalf("HTTP response contract changed: %d", w.Code)
			}
			assertOAuthDiagnostic(t, logs.String(), tc.classification, marker)
		})
	}
}

func assertOAuthDiagnostic(t *testing.T, logText, expected, marker string) {
	t.Helper()
	var lines []string
	for _, line := range strings.Split(logText, "\n") {
		if strings.Contains(line, "oauth_response ") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 || !strings.HasSuffix(lines[0], expected) {
		t.Fatal("missing exact bounded OAuth diagnostic")
	}
	if strings.Contains(lines[0], marker) {
		t.Fatal("synthetic marker leaked into new diagnostic")
	}
}

func TestOAuthSanitizedDiagnosticRepeatedFormResponse(t *testing.T) {
	const marker = "synthetic-query-marker"
	for _, accept := range []string{"application/json", "text/html"} {
		var logs bytes.Buffer
		old := log.Writer()
		log.SetOutput(&logs)
		req := httptest.NewRequest(http.MethodPost, "https://hub.example/oauth/authorize?fixture="+marker, nil)
		req.Header.Set("Accept", accept)
		w := httptest.NewRecorder()
		writeOAuthAlreadyConfirmed(w, req)
		log.SetOutput(old)
		if accept == "application/json" {
			if w.Code != 400 || w.Body.String() != "{\"error\":\"invalid_request\",\"error_description\":\"this authorization request has already been confirmed\"}\n" {
				t.Fatalf("duplicate form response changed: %d", w.Code)
			}
			assertOAuthDiagnostic(t, logs.String(), "endpoint=authorize status=400 error=invalid_request", marker)
		} else {
			if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "text/html") || strings.Contains(logs.String(), "oauth_response ") {
				t.Fatalf("duplicate browser response changed: %d", w.Code)
			}
		}
	}
}

func TestOAuthDiagnosticUnknownRawErrorPreservesResponse(t *testing.T) {
	const marker = "synthetic-secret-like-raw-error"
	for _, tc := range []struct {
		status   int
		fields   map[string]any
		expected string
	}{
		{500, map[string]any{"error": marker, "error_description": marker}, "endpoint=token status=500 error=other"},
		{503, map[string]any{"error": "temporarily_unavailable", "error_description": marker}, "endpoint=token status=503 error=temporarily_unavailable"},
		{200, map[string]any{"access_token": marker}, ""},
	} {
		var logs bytes.Buffer
		old := log.Writer()
		log.SetOutput(&logs)
		got, want := httptest.NewRecorder(), httptest.NewRecorder()
		writeOAuthJSON(got, oauthDiagnosticToken, tc.status, tc.fields)
		writeJSON(want, tc.status, tc.fields)
		log.SetOutput(old)
		if got.Code != want.Code || got.Body.String() != want.Body.String() || got.Header().Get("Content-Type") != want.Header().Get("Content-Type") || got.Header().Get("Content-Length") != want.Header().Get("Content-Length") {
			t.Fatal("response changed")
		}
		if strings.Contains(logs.String(), marker) {
			t.Fatal("synthetic response marker leaked")
		}
		if tc.expected == "" {
			if logs.Len() != 0 {
				t.Fatal("success logged")
			}
			continue
		}
		assertOAuthDiagnostic(t, logs.String(), tc.expected, marker)
	}
}
