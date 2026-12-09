package hub

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStandaloneExecutorRebindRequiresSameOriginForBrowser(t *testing.T) {
	s := New(Config{AdminPassword: "owner-test", RegistryStateFile: filepath.Join(t.TempDir(), "registry.json")})
	for _, action := range []string{"stage_executor_rebind", "cancel_executor_rebind"} {
		r := httptest.NewRequest(http.MethodPost, "https://hub.example.test/admin/api/registry-maintenance", strings.NewReader(`{"action":"`+action+`"}`))
		r.AddCookie(&http.Cookie{Name: adminSessionCookieName, Value: s.signAdminSession(time.Now().Add(time.Hour))})
		r.Header.Set("Origin", "https://sibling.example.test")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "same-origin") {
			t.Errorf("%s: got %d %s", action, w.Code, w.Body)
		}
	}
}

func TestStandaloneExecutorRebindKeepsExistingIdentity(t *testing.T) {
	cfg := Config{CtlToken: "ctl", ShellToken: "legacy-shell", RegistryStateFile: filepath.Join(t.TempDir(), "registry.json")}
	s := New(cfg)
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	fp := sha256.Sum256(pub)
	identity := url.Values{"server_id": {"physical-server"}, "public_key": {enc.EncodeToString(pub)}, "fingerprint": {"SHA256:" + enc.EncodeToString(fp[:])}, "timeout": {"0"}}
	const target = "shell:existing"
	s.agents[target] = &Agent{AgentID: target, Name: "Shell: existing", Kind: "virtual_shell", Transport: "long_poll", Status: "stale", RegisteredAt: 123,
		Meta: map[string]any{"approved": true, "server_id": identity.Get("server_id"), "public_key": identity.Get("public_key"), "fingerprint": identity.Get("fingerprint")}}
	if err := s.saveRegistryStateLocked(); err != nil {
		t.Fatal(err)
	}
	request := func(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	h := s.Handler()
	newToken := enc.EncodeToString(make([]byte, 32))
	stage := `{"action":"stage_executor_rebind","agent_id":"` + target + `","fingerprint":"` + identity.Get("fingerprint") + `","credential_sha256":"` + shellTokenHash(newToken) + `"}`
	if r := request(h, "POST", "/admin/api/registry-maintenance", cfg.CtlToken, stage); r.Code != http.StatusAccepted {
		t.Fatalf("stage: %d %s", r.Code, r.Body)
	}
	const queue = "/queue/existing"
	cancel := strings.Replace(stage, "stage_executor_rebind", "cancel_executor_rebind", 1)
	if r := request(h, "POST", "/admin/api/registry-maintenance", cfg.CtlToken, cancel); r.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", r.Code, r.Body)
	}
	if r := request(h, "GET", queue+"?"+identity.Encode(), newToken, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("cancel left the staged credential active: %d", r.Code)
	}
	if r := request(h, "POST", "/admin/api/registry-maintenance", cfg.CtlToken, stage); r.Code != http.StatusAccepted {
		t.Fatalf("stage after cancellation: %d %s", r.Code, r.Body)
	}
	if r := request(h, "POST", queue+"/result", newToken, "{}"); r.Code != http.StatusUnauthorized {
		t.Fatalf("staged credential may not post results: %d", r.Code)
	}
	identity.Set("identity_refresh", "1")
	r := request(h, "GET", queue+"?"+identity.Encode(), newToken, "")
	var response map[string]any
	if err := json.Unmarshal(r.Body.Bytes(), &response); err != nil || r.Code != 200 {
		t.Fatalf("challenge: %d %s", r.Code, r.Body)
	}
	challenge := firstString(response, "identity_challenge")
	if challenge == "" || response["id"] != nil || firstString(s.agents[target].Meta, shellTokenHashMetaKey) != "" {
		t.Fatalf("stage dispatched work or changed the binding: %#v", response)
	}
	identity.Del("identity_refresh")
	identity.Set("identity_reply", challenge)
	if r := request(h, "GET", queue+"?"+identity.Encode(), newToken, ""); r.Code != http.StatusForbidden {
		t.Fatalf("unsigned challenge accepted: %d", r.Code)
	}
	sig := ed25519.Sign(key, []byte("gptadmin-shell-identity-v1\n"+identity.Encode()))
	identity.Set("identity_signature", enc.EncodeToString(sig))
	if r := request(h, "GET", queue+"?"+identity.Encode(), newToken, ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"identity_accepted":true`) {
		t.Fatalf("identity reply: %d %s", r.Code, r.Body)
	}
	bound := s.agents[target]
	if bound.RegisteredAt != 123 || pendingShellPin(bound).id != "physical-server" || pendingShellPin(bound).credentialHash != shellTokenHash(newToken) {
		t.Fatalf("existing enrollment did not retain its identity and registration time: %#v", bound)
	}
	identity.Del("identity_signature")
	identity.Del("identity_reply")
	h = New(cfg).Handler()
	if r := request(h, "GET", queue+"?"+identity.Encode(), cfg.ShellToken, ""); r.Code != 401 {
		t.Fatalf("legacy credential still authenticated after restart: %d", r.Code)
	}
	if r := request(h, "GET", queue+"?"+identity.Encode(), newToken, ""); r.Code != 200 {
		t.Fatalf("new binding did not survive restart: %d %s", r.Code, r.Body)
	}
	if r := request(h, "GET", "/admin/api/registry-maintenance", newToken, ""); r.Code != 401 {
		t.Fatalf("executor credential gained registry access: %d", r.Code)
	}
}
