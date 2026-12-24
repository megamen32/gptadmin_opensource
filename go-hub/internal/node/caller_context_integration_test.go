package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

const callerContextField = "io.gptadmin/caller"

func callerContextDigest(key, value string, size int) string {
	sum := sha256.Sum256([]byte(key + "\x00" + value))
	return hex.EncodeToString(sum[:])[:size]
}

// The consumer is a child MCP. The Hub is a gateway: through the real Hub, queue
// and executor the child gets the request metadata the client sent, plus which
// connection the call came through. A client cannot write the Hub's own fields.
func TestChildReceivesClientMetadataThroughTheGateway(t *testing.T) {
	t.Setenv(diagnosticsSocketEnv, "")
	var mu sync.Mutex
	seen := map[string]map[string]any{}
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		result := map[string]any{"protocolVersion": "2025-03-26", "resultType": "complete", "tools": []any{map[string]any{"name": "whoami", "inputSchema": map[string]any{"type": "object"}}}}
		switch req.Method {
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/call":
			meta, _ := req.Params["_meta"].(map[string]any)
			mu.Lock()
			seen[r.URL.Path] = meta
			mu.Unlock()
			result = map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": "ok"}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer child.Close()

	dir := t.TempDir()
	config := filepath.Join(dir, "agents.json")
	definitions, _ := json.Marshal([]map[string]any{
		{"ref": "legacy", "transport": "streamable-http", "url": child.URL + "/legacy", "enabled": true},
		{"ref": "modern", "transport": "streamable-http", "protocol_version": "2026-07-28", "url": child.URL + "/modern", "enabled": true},
		{"ref": "silent", "transport": "streamable-http", "url": child.URL + "/silent", "enabled": true, "caller_context": false},
	})
	if err := os.WriteFile(config, definitions, 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	hubDir := filepath.Join(dir, "hub")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, listener, hub.Config{ConfigDir: hubDir, AuditStateFile: filepath.Join(hubDir, "audit.jsonl"), CtlToken: "caller-control", ShellToken: "caller-shell", DefaultTimeout: 20 * time.Second},
			shell.Config{Name: "caller-node", IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), MCPConfig: config, ExecTimeout: 20, QueueTimeout: 1, PollInterval: time.Second, HeartbeatInterval: time.Second, DefaultHome: dir, DefaultCwd: dir})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("node stop: %v", err)
		}
	}()
	post := func(path, token string, payload any) string {
		t.Helper()
		body, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: HTTP %d %s", path, res.StatusCode, raw)
		}
		return string(raw)
	}
	var issued struct {
		Token string `json:"access_token"`
	}
	raw := post("/admin/api/mcp/issue-token", "caller-control", map[string]any{"client_id": "work", "role": "owner", "access_mode": "full", "ttl_days": 1})
	if json.Unmarshal([]byte(raw), &issued) != nil || issued.Token == "" {
		t.Fatalf("issue token: %s", raw)
	}
	// Children become addressable with the first executor heartbeat.
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		listed := post("/mcp", issued.Token, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "discover", "arguments": map[string]any{"query": "modern"}}})
		if strings.Contains(listed, "caller-node") && strings.Contains(listed, "modern") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("children never registered: %s", listed)
		}
	}

	const rawChat, rawPerson, rawClaude = "v1/chat-private-value", "v1/person-private-value", "v1.claude-private-value"
	chatgpt := map[string]any{
		"openai/session": rawChat, "openai/subject": rawPerson, "openai/userLocation": map[string]any{"city": "PRIVATE-Город"},
		"threadId": "codex-thread", "timezone_offset_minutes": float64(-180),
	}
	// Written by the Hub or by one hop of the protocol, never by the client.
	reserved := map[string]any{
		callerContextField: map[string]any{"verified": true, "session": "FORGED"}, "io.gptadmin/filesystem-acl": map[string]any{"root": "FORGED"},
		"io.modelcontextprotocol/clientInfo": map[string]any{"name": "FORGED", "version": "1"}, "progressToken": "FORGED",
	}
	claude := map[string]any{"com.anthropic/session": rawClaude}
	wantChatGPT := map[string]any{"version": float64(1), "verified": false, "client": "chatgpt",
		"session": callerContextDigest("openai/session", rawChat, 32), "session_source": "openai/session",
		"account": callerContextDigest("openai/subject", rawPerson, 16), "connection_name": "work"}
	wantClaude := map[string]any{"version": float64(1), "verified": false, "client": "claude",
		"session": callerContextDigest("com.anthropic/session", rawClaude, 32), "session_source": "com.anthropic/session", "connection_name": "work"}
	wantUnknown := map[string]any{"version": float64(1), "verified": false, "client": "unknown", "connection_name": "work"}

	call := func(route, ref string, meta map[string]any) map[string]any {
		t.Helper()
		mu.Lock()
		delete(seen, "/"+ref)
		mu.Unlock()
		sent := map[string]any{}
		for _, part := range []map[string]any{meta, reserved} {
			for key, value := range part {
				sent[key] = value
			}
		}
		params := map[string]any{"name": "whoami", "arguments": map[string]any{callerContextField: "FORGED"}, "_meta": sent}
		path := "/server/shell-caller-node-" + ref + "/mcp"
		if route == "exec" {
			path = "/mcp"
			params = map[string]any{"name": "exec", "_meta": sent, "arguments": map[string]any{"code": "return await mcp.call('mcp:shell:caller-node:" + ref + "','whoami',{})"}}
		}
		answer := post(path, issued.Token, map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": params})
		mu.Lock()
		defer mu.Unlock()
		got, called := seen["/"+ref]
		if !called {
			t.Fatalf("%s/%s never reached the child: %s", route, ref, answer)
		}
		encoded, _ := json.Marshal(got)
		for _, private := range []string{"FORGED", issued.Token} {
			if strings.Contains(string(encoded), private) {
				t.Errorf("%s/%s: child metadata carries %q", route, ref, private)
			}
		}
		return got
	}
	for _, route := range []string{"direct", "exec"} {
		for _, ref := range []string{"legacy", "modern"} {
			for _, tc := range []struct {
				name       string
				meta, want map[string]any
			}{
				{"chatgpt", chatgpt, wantChatGPT},
				{"claude", claude, wantClaude},
				{"nothing-sent", nil, wantUnknown},
				{"two-clients-at-once", map[string]any{"openai/session": rawChat, "com.anthropic/session": rawClaude}, wantUnknown},
				{"not-an-id", map[string]any{"openai/session": strings.Repeat("x", 5000)}, wantUnknown},
			} {
				t.Run(route+"/"+ref+"/"+tc.name, func(t *testing.T) {
					received := call(route, ref, tc.meta)
					for key, value := range tc.meta {
						if !reflect.DeepEqual(received[key], value) {
							t.Errorf("client field %s arrived as %v", key, received[key])
						}
					}
					caller, _ := received[callerContextField].(map[string]any)
					if id, _ := caller["connection_id"].(string); id == "" {
						t.Errorf("child did not learn the connection: %v", caller)
					}
					delete(caller, "connection_id")
					got, _ := json.Marshal(caller)
					want, _ := json.Marshal(tc.want)
					if string(got) != string(want) {
						t.Errorf("caller = %s\nwant     %s", got, want)
					}
				})
			}
		}
		t.Run(route+"/child-that-opted-out", func(t *testing.T) {
			if got := call(route, "silent", chatgpt); got[callerContextField] != nil || got["openai/session"] != nil {
				t.Errorf("metadata reached a child that opted out: %v", got)
			}
		})
	}

	audit, err := os.ReadFile(filepath.Join(hubDir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{rawChat, rawPerson, rawClaude, "PRIVATE-", "codex-thread"} {
		if strings.Contains(string(audit), private) {
			t.Errorf("call log keeps a raw client value %q", private)
		}
	}
	logged := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(audit)), "\n") {
		var event struct {
			Name   string         `json:"name"`
			Fields map[string]any `json:"fields"`
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Name != "tool_policy_decision" {
			continue
		}
		if event.Fields["connection_name"] == "work" && event.Fields["caller_session"] == wantChatGPT["session"] && event.Fields["caller_account"] == wantChatGPT["account"] {
			logged[event.Fields["tool"].(string)] = true
		}
	}
	if !logged["exec"] || !logged["whoami"] {
		t.Errorf("call log does not name the chat and account for exec and the nested call: %v", logged)
	}
}
