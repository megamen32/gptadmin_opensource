package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodeModeOptInLiteralReuse(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	r = r.WithContext(context.WithValue(r.Context(), connectionContextKey{}, connectionScope{Target: "hub", Key: "fixture-scope"}))
	text := strings.Repeat("😀данные", 100)
	first, _ := codeModeRun(t, s, r, map[string]any{"code": "throw Error('failure')", "draft": map[string]any{"literals": map[string]any{"T": text}}})
	revision := firstString(first, "revision")
	if revision == "" {
		t.Fatalf("failed opted-in submission lacks revision: %v", first)
	}
	store, err := s.contentStoreForExec()
	if err != nil {
		t.Fatal(err)
	}
	sources, err := store.Sources(operationPrincipal(r))
	if err != nil || len(sources) != 0 {
		t.Fatalf("draft visible in generic content sources: %v %v", sources, err)
	}
	if _, err := store.Read(operationPrincipal(r), revision, 1, 0, 0, true); err == nil {
		t.Fatal("draft readable through generic content API")
	}
	second, status := codeModeRun(t, s, r, map[string]any{"code": "return {text:T, old:typeof priorGlobal}", "reuse": map[string]any{"revision": revision, "literals": []any{"T"}}})
	result := mapValue(second["result"])
	if status != 200 || result["text"] != text || result["old"] != "undefined" {
		t.Fatalf("literal reuse failed: %v", second)
	}
	read, status := codeModeRun(t, s, r, map[string]any{"draft_read": map[string]any{"revision": revision, "limit": 8}})
	if status != http.StatusOK || mapValue(read["result"])["excerpt"] != "throw Er" {
		t.Fatalf("bounded excerpt: %v", read)
	}
	_, status = codeModeRun(t, s, r, map[string]any{"draft_read": map[string]any{"revision": revision, "limit": 4096}})
	if status != http.StatusBadRequest {
		t.Fatal("draft excerpt ignored configured output budget")
	}
	other := r.WithContext(context.WithValue(r.Context(), connectionContextKey{}, connectionScope{Target: "hub", Key: "other"}))
	_, status = codeModeRun(t, s, other, map[string]any{"code": "return T", "reuse": map[string]any{"revision": revision, "literals": []any{"T"}}})
	if status != http.StatusNotFound {
		t.Fatal("foreign connection can access draft")
	}
	if _, err = store.db.Exec(`UPDATE content_sources SET expires=? WHERE id=?`, time.Now().Add(-time.Minute).Unix(), revision); err != nil {
		t.Fatal(err)
	}
	_, status = codeModeRun(t, s, r, map[string]any{"code": "return T", "reuse": map[string]any{"revision": revision, "literals": []any{"T"}}})
	if status != http.StatusNotFound {
		t.Fatal("expired draft remained accessible")
	}
}

func TestCodeModeDraftSensitiveAndUnscoped(t *testing.T) {
	s, unscoped := codeModeFixture(t)
	defer s.Close()
	scoped := unscoped.WithContext(context.WithValue(unscoped.Context(), connectionContextKey{}, connectionScope{Key: "scope"}))
	for _, tc := range []struct {
		request *http.Request
		literal string
	}{{unscoped, "normal text"}, {scoped, "Bearer synthetic-secret-value"}} {
		result, _ := codeModeRun(t, s, tc.request, map[string]any{"code": "throw Error('failure')", "draft": map[string]any{"literals": map[string]any{"T": tc.literal}}})
		if firstString(result, "revision") != "" {
			t.Fatalf("sensitive or unscoped draft retained: %v", result)
		}
	}
}

func TestCodeModeDraftRejectsKnownVaultSecret(t *testing.T) {
	s := newSecretTestServer(t)
	createReadySecretForTest(t, s, "FIXTURE", "fixture-private-value")
	r := httptest.NewRequest("POST", "/mcp", nil)
	r = requestWithAuthClaims(r, map[string]any{"sub": "owner", "client_id": "client", "scope": "gptadmin.read gptadmin.exec", "access_mode": accessModeFull})
	r = r.WithContext(context.WithValue(r.Context(), connectionContextKey{}, connectionScope{Key: "scope"}))
	out, _ := codeModeRun(t, s, r, map[string]any{"code": "throw Error('failure')", "draft": map[string]any{"literals": map[string]any{"T": "fixture-private-value"}, "status": true}})
	if firstString(out, "revision") != "" || out["retention"] != "unavailable" {
		t.Fatalf("vault secret retained: %v", out)
	}
}

func TestCodeModeDraftLimitsAndValidation(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	r = r.WithContext(context.WithValue(r.Context(), connectionContextKey{}, connectionScope{Key: "scope"}))
	store, err := s.contentStoreForExec()
	if err != nil {
		t.Fatal(err)
	}
	store.limits.MaxSources = 1
	args := func(text string) map[string]any {
		return map[string]any{"code": "throw Error('failed')", "draft": map[string]any{"literals": map[string]any{"T": text}, "status": true}}
	}
	first, _ := codeModeRun(t, s, r, args("first"))
	revision := firstString(first, "revision")
	if revision == "" || first["retention"] != "retained" {
		t.Fatalf("draft not retained: %v", first)
	}
	second, _ := codeModeRun(t, s, r, args("second"))
	if second["retention"] != "unavailable" || firstString(second, "revision") != "" || firstString(mapValue(second["error"]), "code") != "script_error" {
		t.Fatalf("quota changed execution or retained extra draft: %v", second)
	}
	for _, names := range [][]any{{"T", "T"}, {"unknown"}, {"T;throw 1"}} {
		response, status := codeModeRun(t, s, r, map[string]any{"code": "return 1", "reuse": map[string]any{"revision": revision, "literals": names}})
		if status != http.StatusBadRequest {
			t.Fatalf("invalid bindings accepted: %v", response)
		}
	}
	_, status := s.callCodeModeToolMode(r, map[string]any{"code": "return 1", "reuse": map[string]any{"revision": revision, "literals": []any{"T"}}}, true)
	if status != http.StatusForbidden {
		t.Fatal("read-only mode accessed draft")
	}
	_, status = codeModeRun(t, s, r, map[string]any{"draft_delete": map[string]any{"revision": revision}})
	if status != http.StatusOK {
		t.Fatal("draft deletion failed")
	}
	_, status = codeModeRun(t, s, r, map[string]any{"code": "return T", "reuse": map[string]any{"revision": revision, "literals": []any{"T"}}})
	if status != http.StatusNotFound {
		t.Fatal("deleted draft remained available")
	}
	ordinary, status := codeModeRun(t, s, r, map[string]any{"code": "return 42"})
	if status != http.StatusOK || intFromAny(ordinary["result"]) != 42 {
		t.Fatalf("ordinary client failed: %v", ordinary)
	}
}

func TestCodeModeConcurrentDrafts(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	r = r.WithContext(context.WithValue(r.Context(), connectionContextKey{}, connectionScope{Key: "scope"}))
	const count = 4
	var wg sync.WaitGroup
	refs := make(chan string, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out, _ := s.callCodeModeTool(r, map[string]any{"code": "throw Error('failed')", "draft": map[string]any{"literals": map[string]any{"T": fmt.Sprintf("%d", i)}}})
			refs <- firstString(out, "revision")
		}(i)
	}
	wg.Wait()
	close(refs)
	seen := map[string]bool{}
	for ref := range refs {
		if ref == "" || seen[ref] {
			t.Fatalf("concurrent draft lost or reused: %q", ref)
		}
		seen[ref] = true
	}
}

func TestCodeModeDraftRejectsDuplicateWireKeys(t *testing.T) {
	for _, raw := range []string{
		`{"params":{"arguments":{"draft":{"literals":{"T":"first","T":"second"}}}}}`,
		`{"params":{"arguments":{"dr\u0061ft":{"literals":{"T":"first","T":"second"}}}}}`,
		`{"params":{"arguments":{"draft":{},"draft":null}}}`,
	} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(raw))
		var body map[string]any
		if readJSON(r, &body) == nil {
			t.Fatalf("ambiguous duplicate literal accepted: %s", raw)
		}
	}
}

func TestCodeModeDraftNeverReplicatesAfterStandbyEnabled(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	r = r.WithContext(context.WithValue(r.Context(), connectionContextKey{}, connectionScope{Key: "scope"}))
	out, _ := codeModeRun(t, s, r, map[string]any{"code": "throw Error('failure')", "draft": map[string]any{"literals": map[string]any{"T": "private"}}})
	revision := firstString(out, "revision")
	if revision == "" {
		t.Fatal("draft not retained")
	}
	store, err := s.contentStoreForExec()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.db.Exec("ALTER TABLE content_sources ADD COLUMN standby_generation TEXT NOT NULL DEFAULT ''"); err != nil {
		t.Fatal(err)
	}
	var copied atomic.Int32
	store.standby = &contentCopyHooks{generation: "new", put: func(context.Context, contentCopy) error { copied.Add(1); return nil }}
	if err := store.publishContent(context.Background(), s.codeDraftPrincipal(r), revision); err != nil || copied.Load() != 0 {
		t.Fatalf("draft replicated after standby enabled: copies=%d err=%v", copied.Load(), err)
	}
}

func TestCodeModeDraftRealMCP(t *testing.T) {
	var effects atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		args := mapValue(body["arguments"])
		argv := outputRows(args["argv"])
		if len(argv) == 0 {
			t.Errorf("unexpected request: %v", body)
			return
		}
		out := ""
		switch argv[0] {
		case "effect":
			effects.Add(1)
		case "digest":
			text, _ := args["stdin"].(string)
			hash := sha256.Sum256([]byte(text))
			out = fmt.Sprintf("%s %d", hex.EncodeToString(hash[:]), len(text))
		default:
			t.Errorf("unexpected action")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "completed", "response": map[string]any{"stdout": out, "returncode": 0}})
	}))
	defer peer.Close()
	s := peerTestHub(t, "fixture-relay-token", map[string]string{"shell:fixture": peer.URL})
	endpoint := httptest.NewServer(s.Handler())
	defer endpoint.Close()
	s.cfg.OAuthClientSecret = "fixture-signing-key-not-a-real-secret"
	s.cfg.PublicOrigin = endpoint.URL
	s.cfg.MCPResource = endpoint.URL
	clientID, binding := "draft-test-client", "oauth-connection-draft-test"
	s.mu.Lock()
	s.oauthClients[clientID] = oauthClientMetadata{CreatedAt: time.Now().Unix(), RedirectURIs: []string{"http://127.0.0.1/callback"}}
	s.oauthClients[binding] = oauthClientMetadata{CreatedAt: time.Now().Unix(), RegistrationID: clientID, RedirectURIs: []string{"http://127.0.0.1/callback"}}
	otherBinding := "oauth-connection-draft-other"
	s.oauthClients[otherBinding] = oauthClientMetadata{CreatedAt: time.Now().Unix(), RegistrationID: clientID, RedirectURIs: []string{"http://127.0.0.1/callback"}}
	err := s.saveOAuthClientsStateLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.issueOAuthConnectionToken(managedMCPToken{ClientID: clientID, OAuthBindingID: binding, Audience: endpoint.URL, Scope: "gptadmin.read gptadmin.exec"})
	if err != nil {
		t.Fatal(err)
	}
	call := func(args map[string]any) (map[string]any, int, int) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "exec", "arguments": args}})
		req, _ := http.NewRequest(http.MethodPost, endpoint.URL+"/mcp", bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := endpoint.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var wire map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(wire)
		body := mapValue(mapValue(wire["result"])["structuredContent"])
		if len(body) == 0 {
			t.Fatalf("MCP rejected request: %v", wire)
		}
		return body, len(payload), len(encoded)
	}
	text := strings.Repeat("данные😀", 3000)
	first, originalBytes, firstResponse := call(map[string]any{"code": "globalThis.priorGlobal=1; await mcp.shell('shell:fixture',{argv:['effect']}); throw Error('failed');", "draft": map[string]any{"literals": map[string]any{"T": text}}})
	revision := firstString(first, "revision")
	if revision == "" {
		t.Fatalf("no revision: %v", first)
	}
	read, _, _ := call(map[string]any{"draft_read": map[string]any{"revision": revision, "limit": 20}})
	if len(firstString(mapValue(read["result"]), "excerpt")) > 20 {
		t.Fatal("excerpt not bounded")
	}
	second, retryBytes, retryResponse := call(map[string]any{"code": "if(typeof priorGlobal!=='undefined') throw Error('global survived'); return await mcp.shell('shell:fixture',{argv:['digest'],stdin:T});", "reuse": map[string]any{"revision": revision, "literals": []string{"T"}}})
	hash := sha256.Sum256([]byte(text))
	want := fmt.Sprintf("%s %d", hex.EncodeToString(hash[:]), len(text))
	if effects.Load() != 1 || firstString(mapValue(second["result"]), "stdout") != want {
		t.Fatalf("correction failed: effects=%d first=%v result=%v want=%s", effects.Load(), first, second, want)
	}
	firstToken := token
	token, err = s.issueOAuthConnectionToken(managedMCPToken{ClientID: clientID, OAuthBindingID: otherBinding, Audience: endpoint.URL, Scope: "gptadmin.read gptadmin.exec"})
	if err != nil {
		t.Fatal(err)
	}
	foreign, _, _ := call(map[string]any{"code": "return T", "reuse": map[string]any{"revision": revision, "literals": []string{"T"}}})
	if firstString(mapValue(foreign["error"]), "code") != "draft_unavailable" {
		t.Fatalf("other OAuth grant could read draft: %v", foreign)
	}
	s.mu.Lock()
	metadata := s.oauthClients[binding]
	metadata.Revoked = true
	s.oauthClients[binding] = metadata
	err = s.saveOAuthClientsStateLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "exec", "arguments": map[string]any{"draft_read": map[string]any{"revision": revision}}}})
	req, _ := http.NewRequest(http.MethodPost, endpoint.URL+"/mcp", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+firstToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := endpoint.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked grant accepted: HTTP %d", resp.StatusCode)
	}
	t.Logf("digest=%s literal_bytes=%d original_request=%d retry_request=%d failure_response=%d retry_response=%d effects=%d", hex.EncodeToString(hash[:]), len(text), originalBytes, retryBytes, firstResponse, retryResponse, effects.Load())
}
