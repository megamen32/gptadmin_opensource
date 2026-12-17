package hub

import (
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOAuthSiblingGrantRetryIsolation(t *testing.T) {
	const resource = "https://hub.example"
	s := New(Config{ConfigDir: t.TempDir(), PublicOrigin: resource, MCPResource: resource, OAuthClientSecret: "fixture"})
	defer s.Close()
	registerOAuthFixture(s, url.Values{"client_id": {"same-client"}, "redirect_uri": {resource + "/cb"}})
	deliveries := map[string]bool{}
	submit := func(token string, want int) string {
		t.Helper()
		claims, err := s.verifyJWT(token)
		if err != nil {
			t.Fatal(err)
		}
		r := requestWithAuthClaims(httptest.NewRequest("POST", "/", nil), claims)
		r.Header.Set("Authorization", "Bearer "+token)
		result, status := s.executeMCPTool(r, "shell:host", "shell_exec", map[string]any{"cmd": "echo once"}, true, time.Second, "same-key")
		if status != want || (want == 200 && firstString(result, "job_id") == "") {
			t.Fatal(status, result)
		}
		if want != 200 {
			return ""
		}
		// ADR 0005: refresh preserves the executor operation, not a delivery ID.
		id := firstString(result, "job_id")
		w := httptest.NewRecorder()
		s.pollShellQueue(w, httptest.NewRequest("GET", "/queue/host?timeout=1&durable_accept=1&protected_output=1", nil), "host")
		offer := decodeJSONObject(t, w.Body.String())
		operation := firstString(offer, "operation_id")
		if deliveries[id] || offer["id"] != id || offer["idempotency_key"] != "same-key" || operation == "" {
			t.Fatalf("invalid delivery or operation identity: HTTP %d", w.Code)
		}
		ack := httptest.NewRecorder()
		s.queue(ack, httptest.NewRequest("POST", "/queue/host/accept", strings.NewReader(`{"id":"`+id+`"}`)))
		if ack.Code != 200 {
			t.Fatalf("accept HTTP %d", ack.Code)
		}
		deliveries[id] = true
		return operation
	}
	legacy, err := s.issueOAuthAccessToken("same-client", resource, "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	submit(legacy, 428)
	var sibling string
	for range 2 {
		refresh, grant, err := s.issueOAuthRefreshToken("same-client", resource, "gptadmin.read gptadmin.exec")
		if err != nil {
			t.Fatal(err)
		}
		access, err := s.issueOAuthConnectionToken(grant)
		if err != nil {
			t.Fatal(err)
		}
		operation := submit(access, 200)
		if operation == sibling {
			t.Fatal("sibling reused executor operation")
		}
		sibling = operation
		for range 2 {
			form := url.Values{"grant_type": {"refresh_token"}, "client_id": {"same-client"}, "refresh_token": {refresh}, "resource": {resource}}
			w := oauthInventoryRequestBody(t, s, "POST", "/oauth/token", "", form.Encode(), "application/x-www-form-urlencoded")
			body := decodeJSONObject(t, w.Body.String())
			refresh = firstString(body, "refresh_token")
			if submit(firstString(body, "access_token"), 200) != operation {
				t.Fatal("rotation split grant")
			}
		}
	}
}

func TestOAuthDurableSiblingLineages(t *testing.T) {
	const client, resource = "legacy", "https://hub.example"
	cfg := Config{ConfigDir: t.TempDir(), PublicOrigin: resource, MCPResource: resource, OAuthClientSecret: "fixture"}
	s := New(cfg)
	s.oauthClients[client] = oauthClientMetadata{CreatedAt: 42, Role: "client", RedirectURIs: []string{resource + "/cb"}}
	if err := s.saveOAuthClientsStateLocked(); err != nil {
		t.Fatal(err)
	}
	grants := map[string]string{}
	for range 2 {
		token, record, err := s.issueOAuthRefreshToken(client, resource, "gptadmin.read")
		if err != nil {
			t.Fatal(err)
		}
		grants[record.ID] = token
	}
	for range 3 {
		s.Close()
		s = New(cfg)
		for id, token := range grants {
			form := url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {token}, "resource": {resource}}
			w := oauthInventoryRequestBody(t, s, "POST", "/oauth/token", "", form.Encode(), "application/x-www-form-urlencoded")
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
			body := decodeJSONObject(t, w.Body.String())
			claims, err := s.verifyJWT(firstString(body, "access_token"))
			if err != nil || firstString(claims, "connection_id") != id || oauthConnectionID(claims) != client {
				t.Fatal("lost lineage or changed legacy binding", err)
			}
			if _, ok := s.oauthRefreshTokenRecord(token, client, resource); ok {
				t.Fatal("spent token accepted")
			}
			grants[id] = firstString(body, "refresh_token")
		}
	}
	s.Close()
}

func TestOAuthRegistrationRecoveryRequiresOriginalRecord(t *testing.T) {
	s := authContinuityNode(t, "writer", "")
	id, redirect := "registration", "https://app.example/callback"
	active, first, err := s.issueOAuthRefreshToken(id, s.cfg.MCPResource, "gptadmin.read")
	if err != nil {
		t.Fatal(err)
	}
	second, next, err := newOAuthRefreshToken(id, s.cfg.MCPResource, "gptadmin.read", s.now())
	if err != nil || !s.rotateOAuthRefreshToken(active, first, next) {
		t.Fatal("fixture rotation failed", err)
	}
	sibling, _, err := s.issueOAuthRefreshToken(id, s.cfg.MCPResource, "gptadmin.read")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.restoreOriginalOAuthRegistration(id, redirect); err == nil {
		t.Fatal("refresh history alone restored registration")
	}
	original := oauthClientMetadata{CreatedAt: 42, Role: "client", RedirectURIs: []string{redirect}}
	archive := filepath.Join(s.cfg.ConfigDir, oauthClientsStateFilename)
	if err := writeAccessStateJSON(archive, oauthClientsState{Clients: map[string]oauthClientMetadata{id: original}}, oauthClientsStateMaxBytes); err != nil {
		t.Fatal(err)
	}
	if err := s.restoreOriginalOAuthRegistration(id, "https://wrong.example/callback"); err == nil {
		t.Fatal("unverified callback restored a registration")
	}
	if err := s.restoreOriginalOAuthRegistration(id, redirect); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	got := s.oauthClients[id]
	s.mu.Unlock()
	if got.CreatedAt != original.CreatedAt || got.Role != original.Role || len(got.RedirectURIs) != 1 || got.RedirectURIs[0] != redirect {
		t.Fatalf("original metadata not preserved: %+v", got)
	}
	if err := s.restoreOriginalOAuthRegistration(id, redirect); err == nil {
		t.Fatal("existing registration was overwritten")
	}
	for token, want := range map[string]bool{active: false, second: true, sibling: true} {
		if _, valid := s.oauthRefreshTokenRecord(token, id, s.cfg.MCPResource); valid != want {
			t.Fatal("recovery changed credential validity")
		}
	}
}
