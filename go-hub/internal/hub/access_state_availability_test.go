package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// File-boundary regression. Native acceptance exercises the same outage and
// recovery through a packaged Node and a real executor before release.
func TestAccessStateAvailabilityRecoversWithoutReauthorization(t *testing.T) {
	for _, mode := range []string{"legacy", "writer"} {
		for _, store := range []string{"profiles", "managed", "oauth"} {
			t.Run(mode+"/"+store, func(t *testing.T) {
				var s *Server
				if mode == "writer" {
					s = authContinuityNode(t, "writer", "")
				} else {
					s = New(Config{ConfigDir: t.TempDir(), CtlToken: "fixture-owner", OAuthClientSecret: "fixture-signing", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example/mcp"})
					t.Cleanup(func() { s.Close() })
				}
				token, record, err := s.issueManagedMCPToken("availability-fixture", 7, s.cfg.PublicOrigin, s.cfg.MCPResource)
				if err != nil {
					t.Fatal(err)
				}
				profile, status := availabilityToolTest(t, s, "fixture-owner", "access_profiles", map[string]any{
					"action": "create", "id": "availability-policy", "profile": map[string]any{"access_mode": "full", "approval_mode": "unrestricted", "allowed_targets": []string{"*"}, "allowed_tools": []string{"*"}},
				})
				if status != 200 {
					t.Fatalf("profile create: %d", status)
				}
				_, status = availabilityToolTest(t, s, "fixture-owner", "access_clients", map[string]any{"action": "bind", "id": record.ID, "profile_id": "availability-policy", "profile_version": 1, "binding_revision": 0, "confirm": true})
				if status != 200 {
					t.Fatalf("bind: %d", status)
				}
				call := func() (int, []byte, http.Header) {
					w := authContinuityHTTP(s, http.MethodPost, "/mcp", token, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"shell_exec","limit":1}}}`))
					return w.Code, w.Body.Bytes(), w.Header()
				}
				code, body, _ := call()
				if code != 200 || bytes.Contains(body, []byte("denies this facade")) {
					t.Fatalf("initial call: %d %s", code, body)
				}
				path := s.accessProfilesStatePath()
				switch store {
				case "managed":
					path = s.managedMCPStatePath()
				case "oauth":
					path = s.oauthClientsStatePath()
				}
				saved, err := os.ReadFile(path)
				if os.IsNotExist(err) && store == "oauth" {
					saved = []byte(`{"clients":{}}`)
					err = nil
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.WriteFile(path, saved, 0600) })
				damaged := []byte(`{"fixture_corruption":`)
				if store == "profiles" {
					var state accessProfilesState
					if err := json.Unmarshal(saved, &state); err != nil {
						t.Fatal(err)
					}
					invalid := cloneAccessProfile(state.Profiles["availability-policy"])
					invalid.ID = "private-invalid-fixture"
					invalid.AccessMode = "not-an-access-mode"
					state.Profiles[invalid.ID] = invalid
					damaged, err = json.Marshal(state)
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(path, damaged, 0600); err != nil {
					t.Fatal(err)
				}
				code, body, headers := call()
				if code != http.StatusServiceUnavailable {
					t.Fatalf("unreadable %s became a credential/policy denial: HTTP %d %s", store, code, body)
				}
				var failure map[string]any
				if err := json.Unmarshal(body, &failure); err != nil {
					t.Fatal(err)
				}
				if failure["reason_code"] != "access_state_unavailable" || failure["executed"] != false || failure["retryable"] != true || headers.Get("Retry-After") != "1" || headers.Get("WWW-Authenticate") != "" {
					t.Fatalf("outage must be a pre-execution retryable failure, not a reconnect: %s headers=%v", body, headers)
				}
				if strings.Contains(string(body), path) || strings.Contains(string(body), "private-invalid-fixture") || strings.Contains(string(body), token) {
					t.Fatal("outage response discloses state contents")
				}
				if err := os.WriteFile(path, saved, 0600); err != nil {
					t.Fatal(err)
				}
				code, body, _ = call()
				if code != 200 || bytes.Contains(body, []byte("denies this facade")) {
					t.Fatalf("same credential did not recover: %d %s", code, body)
				}
				_, status = availabilityToolTest(t, s, "fixture-owner", "access_profiles", map[string]any{"action": "update", "id": "availability-policy", "etag": profile["etag"], "profile": map[string]any{"access_mode": "full", "approval_mode": "unrestricted", "allowed_targets": []string{"*"}, "allowed_tools": []string{"exec"}}})
				if status != 200 {
					t.Fatalf("real restriction: %d", status)
				}
				code, body, _ = call()
				if code != 200 || !bytes.Contains(body, []byte("access profile denies this facade")) {
					t.Fatalf("real profile restriction changed: %d %s", code, body)
				}
			})
		}
	}
}

// The native mode requires the ordinary instruction receipt even for fixtures.
func availabilityToolTest(t *testing.T, s *Server, token, name string, args map[string]any) (map[string]any, int) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"target": "hub", "tool": name, "args": args, "detail": "full"})
	receipt := ""
	for attempt := 0; attempt < 2; attempt++ {
		r := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		if receipt != "" {
			r.Header.Set("X-GPTAdmin-Context", receipt)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		var data map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		if w.Code == 428 && data["executed"] == false && firstString(data, "context") != "" {
			receipt = firstString(data, "context")
			continue
		}
		if result, ok := data["response"].(map[string]any); ok {
			return result, w.Code
		}
		return data, w.Code
	}
	t.Fatal("instruction receipt rejected")
	return nil, 0
}
