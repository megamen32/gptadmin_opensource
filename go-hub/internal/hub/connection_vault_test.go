package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func vaultAdmin(t *testing.T, s *Server, body map[string]any, code int) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", "https://hub.example/admin/api/secrets", strings.NewReader(string(raw)))
	r.Header.Set("Origin", "https://hub.example")
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: adminSessionCookieName, Value: s.signAdminSession(time.Now().Add(time.Hour))})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != code || strings.Contains(w.Body.String(), "fixture-value") {
		t.Fatalf("%s: status=%d want=%d", body["action"], w.Code, code)
	}
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func vaultClient(t *testing.T, s *Server, name string) (string, string) {
	t.Helper()
	token, record, err := s.issueManagedMCPTokenWithMode(name, 7, s.cfg.PublicOrigin, s.cfg.MCPResource, "full", "developer", "client")
	if err != nil {
		t.Fatal(err)
	}
	return token, record.ID
}

func vaultCall(t *testing.T, s *Server, token, name string, args map[string]any) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	r := httptest.NewRequest("POST", "https://hub.example/mcp", strings.NewReader(string(raw)))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if strings.Contains(w.Body.String(), "fixture-value") {
		t.Fatal("value leaked")
	}
	return w.Body.String()
}

func TestConnectionSecretSetsRestart(t *testing.T) {
	cfg := Config{ConfigDir: t.TempDir(), CtlToken: "ctl", AdminPassword: "synthetic", OAuthClientSecret: "synthetic-key", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"}
	s := New(cfg)
	defer func() { s.Close() }()
	vaultProfile(t, s, "developer", []string{"secret_status", "secret_request", "schema"})
	alice, a := vaultClient(t, s, "alice")
	bob, b := vaultClient(t, s, "bob")
	create := func(name string) string {
		return firstString(vaultAdmin(t, s, map[string]any{"action": "create_set", "name": name, "confirm": true}, 200), "set_id")
	}
	red, blue := create("red"), create("blue")
	bind := func(id, set string, rev int) {
		vaultAdmin(t, s, map[string]any{"action": "bind", "connection_id": id, "secret_set": set, "instruction_set": "default", "binding_revision": rev, "confirm": true}, 200)
	}
	bind(a, red, 0)
	bind(b, blue, 0)
	vaultAdmin(t, s, map[string]any{"action": "bind", "connection_id": a, "secret_set": "owner", "instruction_set": "default", "binding_revision": 0, "confirm": true}, 409)
	const registration, redirect = "qa-registration", "https://client.example/callback"
	oauth := func(set string) (string, string) {
		id := oauthBindingPrefix + newID()
		s.mu.Lock()
		s.oauthClients[registration] = oauthClientMetadata{CreatedAt: 25, RedirectURIs: []string{redirect}}
		s.oauthClients[id] = oauthClientMetadata{CreatedAt: 25, RegistrationID: registration, RedirectURIs: []string{redirect}, ProfileID: "developer"}
		err := s.saveOAuthClientsStateLocked()
		s.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		code := oauthCode{ClientID: registration, ConnectionID: id, Resource: cfg.MCPResource, RedirectURI: redirect, Scope: "gptadmin.read gptadmin.exec"}
		_, grant, err := s.issueOAuthConnectionRefresh(code, cfg.MCPResource, redirect, nil)
		if err != nil {
			t.Fatal(err)
		}
		token, err := s.issueOAuthConnectionToken(grant)
		if err != nil {
			t.Fatal(err)
		}
		bind(id, set, 0)
		return token, id
	}
	redOAuth, redID := oauth(red)
	blueOAuth, _ := oauth(blue)
	add := func(name string, sets ...string) string {
		result := vaultAdmin(t, s, map[string]any{"action": "add", "visibility": "sets", "sets": sets, "name": name, "value": "fixture-value", "confirm": true}, 200)
		for _, v := range sliceValue(result["items"]) {
			if firstString(mapValue(v), "name") == name {
				return firstString(mapValue(v), "secret_ref")
			}
		}
		t.Fatal("missing ref")
		return ""
	}
	left, right := add("left", red), add("right", blue)
	both := add("overlap", red, blue)
	if w := accessProfileTestRequest(t, s, "PUT", "/admin/api/instruction-sets/qa-rules", map[string]any{"content": "Independent QA instructions"}, map[string]string{"If-Match": "*"}); w.Code != 200 {
		t.Fatalf("instructions %d", w.Code)
	}
	vaultAdmin(t, s, map[string]any{"action": "bind", "connection_id": a, "secret_set": red, "instruction_set": "qa-rules", "binding_revision": 1, "confirm": true}, 200)
	check := func(token, ref string, want bool) {
		t.Helper()
		body := vaultCall(t, s, token, "secret_status", map[string]any{"secret_ref": ref})
		if (strings.Contains(body, "ready") && strings.Contains(body, ref)) != want {
			t.Fatalf("visibility want=%v %.250s", want, body)
		}
	}
	verify := func() {
		t.Helper()
		check(alice, left, true)
		check(alice, right, false)
		check(bob, left, false)
		check(bob, right, true)
		check(redOAuth, left, true)
		check(redOAuth, right, false)
		check(blueOAuth, left, false)
		check(blueOAuth, right, true)
		check(alice, both, true)
		check(bob, both, true)
		for _, tok := range []string{alice, bob} {
			body := vaultCall(t, s, tok, "schema", map[string]any{"target": "hub", "detail": "full"})
			if strings.Contains(body, "Independent QA instructions") != (tok == alice) {
				t.Fatalf("instruction mismatch %.220s", body)
			}
		}
	}
	verify()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = New(cfg)
	verify()
	rotated := vaultAdmin(t, s, map[string]any{"action": "replace", "ref": both, "value": "fixture-value-next", "confirm": true}, 200)
	for _, v := range sliceValue(rotated["items"]) {
		if firstString(mapValue(v), "name") == "overlap" {
			old := both
			both = firstString(mapValue(v), "secret_ref")
			check(alice, old, false)
			check(bob, old, false)
		}
	}
	verify()
	for _, tok := range []string{alice, bob} {
		r := httptest.NewRequest("POST", "https://hub.example/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		if !s.mcpAuth(httptest.NewRecorder(), r) {
			t.Fatal("auth")
		}
		out, _, err := s.substituteSecretArgsForRequest(r, map[string]any{"x": map[string]any{"$secret": both}})
		if err != nil || out["x"] != "fixture-value-next" {
			t.Fatal("rotation not visible")
		}
	}
	bind(b, "owner", 1)
	check(bob, left, true)
	future := add("future", red)
	check(bob, future, true)
	denied := vaultCall(t, s, bob, "settings_get", map[string]any{})
	if !strings.Contains(denied, "denies") && !strings.Contains(denied, "denied") {
		t.Fatalf("Owner secret selection bypassed action permission: %.220s", denied)
	}
	common := vaultAdmin(t, s, map[string]any{"action": "add", "visibility": "shared", "name": "common", "value": "fixture-value", "confirm": true}, 200)
	var shared string
	for _, v := range sliceValue(common["items"]) {
		if firstString(mapValue(v), "name") == "common" {
			shared = firstString(mapValue(v), "secret_ref")
		}
	}
	check(alice, shared, true)
	bind(b, "shared", 2)
	check(bob, shared, true)
	check(bob, left, false)
	bind(b, "none", 3)
	check(bob, shared, false)
	check(bob, both, false)
	extra, extraID := vaultClient(t, s, "revoke")
	bind(extraID, red, 0)
	check(extra, left, true)
	for id, token := range map[string]string{redID: redOAuth, extraID: extra} {
		if w := accessProfileTestRequest(t, s, "DELETE", "/admin/api/clients/"+id, nil, nil); w.Code != 200 {
			t.Fatalf("revoke %d", w.Code)
		}
		check(token, left, false)
		vaultAdmin(t, s, map[string]any{"action": "binding", "connection_id": id}, 409)
	}
	check(blueOAuth, right, true)
	vaultAdmin(t, s, map[string]any{"action": "delete_set", "secret_set": red, "confirm": true}, 200)
	check(alice, left, false)
	check(alice, both, false)
	check(alice, shared, false)
	bind(b, blue, 4)
	check(bob, both, true)
	vaultAdmin(t, s, map[string]any{"action": "delete", "ref": both, "confirm": true}, 200)
	check(bob, both, false)
}
