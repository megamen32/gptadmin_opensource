package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMissingOAuthRegistrationIsAuditedWithoutRequestSecrets(t *testing.T) {
	s := New(Config{CtlToken: "fixture-owner", AdminPassword: "fixture-password", ConfigDir: t.TempDir()})
	h := s.Handler()
	values := url.Values{"client_id": {"https://client.example/private?identity=client-secret"}, "redirect_uri": {"https://callback.example/private?ticket=callback-secret"}, "resource": {"https://resource.example/private"}, "state": {"state-secret"}, "code_challenge": {"challenge-secret"}, "password": {"fixture-password"}}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		var req *http.Request
		if method == http.MethodGet {
			req = httptest.NewRequest(method, "/oauth/authorize?"+values.Encode(), nil)
		} else {
			req = httptest.NewRequest(method, "/oauth/authorize", strings.NewReader(values.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.Header.Set("X-Request-ID", "fixture-"+method)
		req.Header.Set("Referer", "https://referer.example/path?secret=referer-secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 400 || result["error"] != "invalid_client" {
			t.Fatalf("%s status=%d body=%s err=%v", method, w.Code, w.Body.String(), err)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/api/audit?name=oauth_authorize_denied&limit=100", nil)
	req.Header.Set("Authorization", "Bearer fixture-owner")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("audit status=%d", w.Code)
	}
	var audit struct {
		Events []auditEvent `json:"events"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &audit); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, event := range audit.Events {
		if event.Fields["reason"] == "missing_registration" {
			seen[event.Fields["trace_id"].(string)] = true
			b, _ := json.Marshal(event)
			for _, forbidden := range []string{"client.example", "callback.example", "resource.example", "referer.example", "client-secret", "callback-secret", "state-secret", "challenge-secret", "fixture-password", "referer-secret"} {
				if strings.Contains(string(b), forbidden) {
					t.Fatalf("audit exposed %q: %s", forbidden, b)
				}
			}
		}
	}
	if !seen["fixture-GET"] || !seen["fixture-POST"] {
		t.Fatalf("missing correlated audit events: %v", seen)
	}
}
