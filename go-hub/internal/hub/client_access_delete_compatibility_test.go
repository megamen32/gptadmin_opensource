package hub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientAccessDeleteCompatibility(t *testing.T) {
	cases := []struct {
		name, body      string
		legacy, invalid bool
	}{
		{"bodyless", "", true, false},
		{"null", "null", true, false},
		{"empty-object", "{}", true, false},
		{"spaced-object", "{  }", true, false},
		{"empty-key-is-conditional", "{\"request_key\":\"\"}", false, false},
		{"false-confirm-is-conditional", "{\"confirm\":false}", false, false},
		{"array-is-invalid", "[]", false, true},
		{"unknown-field-is-invalid", "{\"unexpected\":true}", false, true},
	}
	for _, continuity := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("continuity=%t/%s", continuity, tc.name), func(t *testing.T) {
				var s *Server
				if continuity {
					s = authContinuityNode(t, "writer", "")
				} else {
					s = New(Config{ConfigDir: t.TempDir(), CtlToken: "fixture-owner", PublicOrigin: "https://hub.example", OAuthClientSecret: "fixture-signing"})
					t.Cleanup(func() { s.Close() })
				}
				token, record, err := s.issueManagedMCPToken("delete-compatibility", 7, s.cfg.PublicOrigin, s.cfg.PublicOrigin)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodDelete, "/admin/api/clients/"+record.ID, strings.NewReader(tc.body))
				req.Header.Set("Authorization", "Bearer fixture-owner")
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				s.Handler().ServeHTTP(response, req)
				expected := http.StatusBadRequest
				if tc.legacy {
					expected = http.StatusOK
				} else if !continuity && !tc.invalid {
					expected = http.StatusNotImplemented
				}
				if response.Code != expected {
					t.Fatalf("status=%d want=%d body=%s", response.Code, expected, response.Body.String())
				}
				_, valid := s.verifyManagedMCPToken(token)
				if valid == tc.legacy {
					t.Fatalf("revocation changed for legacy=%t; token valid=%t", tc.legacy, valid)
				}
			})
		}
	}
}
