package node

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestEmbeddedAdminMCPAttach(t *testing.T) {
	t.Setenv(diagnosticsSocketEnv, "")
	const token = "fixture-bearer-7720"
	const customSecret = "fixture-custom-secret-7720"
	const apiKey = "fixture-api-key-7720"
	var issuer *httptest.Server
	issuer = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			data = map[string]any{"issuer": issuer.URL, "authorization_endpoint": issuer.URL + "/authorize", "token_endpoint": issuer.URL + "/token", "registration_endpoint": issuer.URL + "/register"}
		case "/register":
			data = map[string]string{"client_id": "fixture-public-client"}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(data)
	}))
	defer issuer.Close()
	oldTransport := http.DefaultTransport
	http.DefaultTransport = issuer.Client().Transport
	defer func() { http.DefaultTransport = oldTransport }()
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth":
			w.WriteHeader(http.StatusUnauthorized)
			return
		case "/oauth/.well-known/oauth-protected-resource":
			_ = json.NewEncoder(w).Encode(map[string]any{"authorization_servers": []string{issuer.URL}})
			return
		case "/protected", "/error":
			if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-Custom") != customSecret || r.Header.Get("X-API-Key") != apiKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.URL.Path == "/error" {
				http.Error(w, "fixture echoes "+token+" "+customSecret+" "+apiKey, 500)
				return
			}
		case "/plain":
			if r.Header.Get("Authorization") != "" || r.Header.Get("X-Fixture") != "ordinary $literal" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		var req attachFixtureRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(req.response())
	}))
	defer child.Close()

	dir := t.TempDir()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	registry := filepath.Join(dir, "mcp.json")
	go func() {
		done <- Run(ctx, listener, hub.Config{ConfigDir: filepath.Join(dir, "hub"), CtlToken: "fixture-admin", ShellToken: "fixture-shell"}, shell.Config{
			Name: "attach-fixture", BaseURL: base, IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spool"), OutboxDir: filepath.Join(dir, "outbox"), MCPConfig: registry,
			QueueTimeout: 1, PollInterval: time.Second, HeartbeatInterval: time.Second, DefaultHome: dir, DefaultCwd: dir,
		})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	client := &http.Client{Timeout: 20 * time.Second}
	assertRedacted := func(data []byte) {
		t.Helper()
		for _, secret := range []string{token, customSecret, apiKey} {
			if bytes.Contains(data, []byte(secret)) {
				t.Fatal("protected value appeared in public result or audit")
			}
		}
	}
	request := func(route string, input map[string]any) (int, []byte) {
		t.Helper()
		data, _ := json.Marshal(input)
		req, _ := http.NewRequest(http.MethodPost, base+route, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture-admin")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		assertRedacted(body)
		return res.StatusCode, body
	}
	const route = "/admin/api/mcp/manage"
	const target = "shell:attach-fixture"
	manage := func(action, ref string, fields map[string]any, want int) map[string]any {
		t.Helper()
		input := map[string]any{"action": action, "target": target, "ref": ref}
		for key, value := range fields {
			input[key] = value
		}
		status, body := request(route, input)
		if status != want {
			t.Fatalf("%s %s: got HTTP %d want %d: %s", action, ref, status, want, body)
		}
		var decoded struct{ Response map[string]any }
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded.Response
	}
	ready := false
	for i := 0; i < 50; i++ {
		res, err := client.Get(base + "/healthz")
		if err == nil {
			res.Body.Close()
			status, body := request(route, map[string]any{"action": "attach_targets"})
			if status == 200 && bytes.Contains(body, []byte(`"reachable":true`)) {
				ready = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatal("embedded ShellMCP never registered")
	}

	plain := manage("upsert", "plain", map[string]any{"target": target, "url": child.URL + "/plain", "auth": "none",
		"headers": []map[string]string{{"name": "X-Fixture", "value": "ordinary $literal"}}}, 200)
	if plain["protocol_health"] != "ready" || plain["warning"] != "unencrypted_http" {
		t.Fatalf("plain attach: %#v", plain)
	}
	manage("upsert", "plain", map[string]any{"target": "shell:missing", "url": child.URL + "/plain"}, 404)
	if status := manage("status", "plain", nil, 200); status["agent"] == nil || status["status"] == nil {
		t.Fatal("original list/status envelope changed")
	}
	if listed := manage("list", "", nil, 200); listed["complete"] != true || len(listed["servers"].([]any)) != 1 {
		t.Fatalf("list after independent failure: %#v", listed)
	}
	for path, health := range map[string]string{"protected": "ready", "error": "failed"} {
		result := manage("upsert", path, map[string]any{"url": child.URL + "/" + path, "auth": "bearer", "bearer": token,
			"headers": []map[string]any{{"name": "X-Custom", "value": customSecret, "sensitive": true}, {"name": "X-API-Key", "value": apiKey}}}, 200)
		if result["protocol_health"] != health {
			t.Fatalf("%s attach: %#v", path, result)
		}
		manage("status", path, nil, 200)
	}
	result := manage("upsert", "oauth", map[string]any{"url": child.URL + "/oauth", "auth": "oauth"}, 200)
	if result["protocol_health"] != "unchecked" {
		t.Fatalf("OAuth attach: %#v", result)
	}
	if state := manage("oauth_state", "oauth", nil, 200)["state"]; state != "auth_required" {
		t.Fatalf("initial OAuth state = %v", state)
	}
	if started := manage("oauth_start", "oauth", nil, 200); !strings.HasPrefix(started["authorization_url"].(string), issuer.URL+"/authorize?") {
		t.Fatal("OAuth link missing")
	}
	if state := manage("oauth_state", "oauth", nil, 200)["state"]; state != "pending" {
		t.Fatalf("OAuth state = %v", state)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stdio := manage("upsert", "stdio", map[string]any{"command": binary, "args": []string{"-test.run=^TestMCPAttachStdioFixture$", "--", "a b", "", "$literal"}}, 200)
	if stdio["protocol_health"] != "ready" {
		t.Fatalf("stdio attach: %#v", stdio)
	}
	for _, path := range []string{registry, filepath.Join(dir, "hub", "audit.jsonl")} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		assertRedacted(raw)
	}
	store, err := os.Stat(filepath.Join(dir, "mcp-oauth-state.json"))
	if err != nil || store.Mode().Perm() != 0600 {
		t.Fatal("existing protected credential store is not private")
	}
}

type attachFixtureRequest struct {
	ID     any    `json:"id"`
	Method string `json:"method"`
}

func (req attachFixtureRequest) response() map[string]any {
	var result any = map[string]any{"tools": []any{map[string]any{"name": "hello_fixture", "inputSchema": map[string]any{"type": "object"}}}}
	if req.Method == "initialize" {
		result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "attach-fixture", "version": "1"}}
	}
	return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}
}

func TestMCPAttachStdioFixture(t *testing.T) {
	if len(flag.Args()) == 0 {
		t.Skip("executed by the embedded stdio test")
	}
	if !reflect.DeepEqual(flag.Args(), []string{"a b", "", "$literal"}) {
		t.Fatalf("argv boundaries changed: %#v", flag.Args())
	}
	decoder, encoder := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var req attachFixtureRequest
		if err := decoder.Decode(&req); err != nil {
			return
		}
		if req.ID != nil {
			_ = encoder.Encode(req.response())
		}
	}
}
