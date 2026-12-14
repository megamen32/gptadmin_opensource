package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func vaultProfile(t *testing.T, s *Server, id string, tools []string) {
	t.Helper()
	w := accessProfileTestRequest(t, s, "PUT", "/admin/api/access-profiles/"+id, map[string]any{"id": id, "name": id, "access_mode": "full", "approval_mode": approvalModeUnrestricted, "allowed_targets": []string{"hub"}, "allowed_tools": tools}, map[string]string{"If-Match": "*"})
	if w.Code != 200 {
		t.Fatalf("profile %s: %d %s", id, w.Code, w.Body.String())
	}
}

func vaultJWT(t *testing.T, s *Server, subject, profile string) string {
	t.Helper()
	url := s.cfg.PublicOrigin
	jwt, err := s.signJWT(map[string]any{"sub": subject, "client_id": subject, "profile_id": profile, "iss": url, "aud": url, "resource": url, "scope": "gptadmin.read gptadmin.exec", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "kid": defaultJWTKeyID})
	if err != nil {
		t.Fatal(err)
	}
	return jwt
}

func TestAdminSecretsScopes(t *testing.T) {
	s := newSecretTestServer(t)
	s.cfg.AdminPassword = "synthetic"
	s.cfg.OAuthClientSecret = "synthetic-key"
	s.cfg.MCPResource = s.cfg.PublicOrigin
	for _, id := range []string{"ops", "other"} {
		vaultProfile(t, s, id, []string{"secret_request", "secret_status"})
	}
	vaultProfile(t, s, "denied", []string{"discover"})
	session := &http.Cookie{Name: adminSessionCookieName, Value: s.signAdminSession(time.Now().Add(time.Hour))}
	call := func(body string, code int) []map[string]any {
		t.Helper()
		r := httptest.NewRequest("POST", "https://hub.example/admin/api/secrets", strings.NewReader(body))
		r.Header.Set("Origin", "https://hub.example")
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(session)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != code || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "fixture-value") {
			t.Fatalf("unsafe or unexpected response: %d want %d", w.Code, code)
		}
		var out struct{ Items []map[string]any }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Items
	}
	call(`{"action":"add","name":"bad","value":"fixture-value","confirm":true}`, 400)
	call(`{"action":"add","name":"bad","visibility":"profile","profile_id":"missing","value":"fixture-value","confirm":true}`, 400)
	call(`{"action":"add","name":"private","visibility":"profile","profile_id":"ops","value":"fixture-value","confirm":true}`, 200)
	rows := call(`{"action":"add","name":"common","visibility":"shared","value":"fixture-value","confirm":true}`, 200)
	if len(rows) != 2 {
		t.Fatal("missing managed metadata")
	}
	refs := map[string]string{}
	for _, row := range rows {
		refs[firstString(row, "name")] = firstString(row, "secret_ref")
	}
	_, token, err := s.secretStore.createNamedRequest(secretOwnerFingerprintValue("claim:alice"), "legacy", "TEST", time.Minute, false, SecretRequestMeta{Name: "legacy", Remember: true})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := s.secretStore.ConsumeRequest(token, "fixture-value")
	if err != nil {
		t.Fatal(err)
	}
	refs["legacy"] = legacy.Ref
	if got := call(`{"action":"list"}`, 200); len(got) != 2 {
		t.Fatal("legacy record appeared in managed inventory")
	}
	call(`{"action":"delete","ref":"`+legacy.Ref+`","confirm":true}`, 409)
	call(`{"action":"update","ref":"`+legacy.Ref+`","name":"changed","visibility":"shared","confirm":true}`, 409)
	call(`{"action":"update","ref":"`+refs["private"]+`","name":"changed","visibility":"shared","confirm":true}`, 409)
	call(`{"action":"update","ref":"`+refs["common"]+`","name":"changed","visibility":"shared"}`, 400)
	call(`{"action":"update","ref":"`+refs["common"]+`","name":"changed","visibility":"shared","value":"fixture-value","confirm":true}`, 400)
	call(`{"action":"add","name":"private","visibility":"profile","profile_id":"ops","value":"duplicate","confirm":true}`, 409)
	call(`{"action":"replace","ref":"`+refs["private"]+`","visibility":"shared","value":"changed","confirm":true}`, 400)
	check := func(subject, profile string, private, common, old bool) {
		t.Helper()
		jwt := vaultJWT(t, s, subject, profile)
		for name, want := range map[string]bool{"private": private, "common": common, "legacy": old} {
			ref := refs[name]
			r := httptest.NewRequest("POST", "https://hub.example/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"secret_status","arguments":{"secret_ref":"`+ref+`"}}}`))
			r.Header.Set("Authorization", "Bearer "+jwt)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			body := w.Body.String()
			if strings.Contains(body, "fixture-value") || (strings.Contains(body, "ready") && strings.Contains(body, ref)) != want {
				t.Fatalf("%s %s status want %t: %.350s", subject, name, want, body)
			}
			r = httptest.NewRequest("POST", "https://hub.example/mcp", nil)
			r.Header.Set("Authorization", "Bearer "+jwt)
			if !s.mcpAuth(httptest.NewRecorder(), r) {
				if want {
					t.Fatal("auth denied")
				}
				continue
			}
			for _, key := range []string{name, ref} {
				out, _, err := s.substituteSecretArgsForRequest(r, map[string]any{"x": map[string]any{"$secret": key}})
				if (err == nil) != want || (want && out["x"] != "fixture-value") {
					t.Fatalf("%s %s placeholder want %t", subject, name, want)
				}
				env, _, err := s.resolveSecretEnvForRequest(r, "shell:test", map[string]any{"secret_env": map[string]any{"X": key}})
				if (err == nil) != want || (want && mapValue(env["env"])["X"] != "fixture-value") {
					t.Fatalf("%s %s env want %t", subject, name, want)
				}
			}
		}
	}
	check("alice", "ops", true, true, true)
	check("bob", "ops", true, true, false)
	check("carol", "other", false, true, false)
	check("unassigned", "", false, false, false)
	check("restricted", "denied", false, false, false)
	oldRef := refs["common"]
	rows = call(`{"action":"replace","ref":"`+oldRef+`","value":"fixture-value-next","confirm":true}`, 200)
	for _, row := range rows {
		if row["name"] == "common" {
			refs["common"] = firstString(row, "secret_ref")
		}
	}
	if refs["common"] == oldRef {
		t.Fatal("replacement retained the retired reference")
	}
	call(`{"action":"delete","ref":"`+oldRef+`","confirm":true}`, 409)
	call(`{"action":"replace","ref":"`+oldRef+`","value":"stale","confirm":true}`, 409)
	if value, err := s.secretStore.Resolve(refs["common"], sharedVault); err != nil || value != "fixture-value-next" {
		t.Fatal("stale action changed current record")
	}
	if _, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error { delete(profiles, "ops"); return nil }); err != nil {
		t.Fatal(err)
	}
	check("bob", "ops", false, false, false)
	call(`{"action":"replace","ref":"`+refs["private"]+`","value":"orphan","confirm":true}`, 409)
	call(`{"action":"delete","ref":"`+refs["private"]+`"}`, 400)
	call(`{"action":"delete","ref":"`+refs["private"]+`","confirm":true}`, 200)
}
