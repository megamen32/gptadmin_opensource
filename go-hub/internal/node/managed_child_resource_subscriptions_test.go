package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// The subprocess is an actual MCP HTTP child, not an in-process handler.
func TestManagedResourceChildProcess(t *testing.T) {
	if os.Getenv("GPTADMIN_RESOURCE_FIXTURE") != "1" {
		return
	}
	listener, err := net.FileListener(os.NewFile(3, "fixture-listener"))
	if err != nil {
		os.Exit(2)
	}
	var subscriptions atomic.Int64
	var reads, toolCalls atomic.Int64
	var attempts, starts, polls atomic.Int64
	var taskRelease atomic.Bool
	var unsupportedReady atomic.Bool
	var listenersMu sync.Mutex
	listeners := make(map[int64]chan string)
	closed := make(chan struct{}, 10)
	raceReadStarted, raceReadRelease := make(chan struct{}), make(chan struct{})
	var raceStartOnce, raceReleaseOnce sync.Once
	_ = http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/fixture-stats" {
			listenersMu.Lock()
			active := len(listeners)
			listenersMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"subscriptions": subscriptions.Load(), "reads": reads.Load(), "toolCalls": toolCalls.Load(), "taskAttempts": attempts.Load(), "taskStarts": starts.Load(), "taskPolls": polls.Load(), "active": active, "inheritedMarker": os.Getenv("GPTADMIN_TEST_INHERITED_MARKER") == "benign"})
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/fixture-task-release" {
			taskRelease.Store(true)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/fixture-emit" {
			listenersMu.Lock()
			for _, ch := range listeners {
				select {
				case ch <- r.URL.Query().Get("uri"):
				default:
				}
			}
			listenersMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/fixture-enable-unsupported" {
			unsupportedReady.Store(true)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/fixture-race-wait" {
			select {
			case <-raceReadStarted:
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
			}
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/fixture-race-release" {
			raceReleaseOnce.Do(func() { close(raceReadRelease) })
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/fixture-wait-closed" {
			for {
				listenersMu.Lock()
				active := len(listeners)
				listenersMu.Unlock()
				if active == 0 {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				select {
				case <-closed:
				case <-r.Context().Done():
					return
				}
			}
		}
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", 400)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if req.Method == "subscriptions/listen" {
			if r.URL.Path == "/unsupported" && !unsupportedReady.Load() {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "fixture unsupported"}})
				return
			}
			if r.URL.Path == "/denied" {
				http.Error(w, "fixture denied", http.StatusForbidden)
				return
			}
			listenerID := subscriptions.Add(1)
			events := make(chan string, 1)
			listenersMu.Lock()
			listeners[listenerID] = events
			listenersMu.Unlock()
			defer func() {
				listenersMu.Lock()
				delete(listeners, listenerID)
				listenersMu.Unlock()
				select {
				case closed <- struct{}{}:
				default:
				}
			}()
			w.Header().Set("Content-Type", "text/event-stream")
			filter, _ := req.Params["notifications"].(map[string]any)
			accepted := map[string]any{}
			if uris, ok := filter["resourceSubscriptions"]; ok {
				accepted["resourceSubscriptions"] = uris
			}
			if filter["resourcesListChanged"] == true {
				accepted["resourcesListChanged"] = true
			}
			ack := map[string]any{"jsonrpc": "2.0", "method": "notifications/subscriptions/acknowledged", "params": map[string]any{"notifications": accepted, "_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": req.ID}}}
			fmt.Fprintf(w, "data: %s\n\n", mustFixtureJSON(ack))
			w.(http.Flusher).Flush()
			if filter["resourcesListChanged"] == true {
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/list_changed\",\"params\":{\"_meta\":{\"io.modelcontextprotocol/subscriptionId\":%s}}}\n\n", mustFixtureJSON(req.ID))
			}
			if uris, ok := filter["resourceSubscriptions"].([]any); ok && len(uris) > 0 {
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/updated\",\"params\":{\"uri\":\"fixture://foreign\",\"_meta\":{\"io.modelcontextprotocol/subscriptionId\":%s}}}\n\n", mustFixtureJSON(req.ID))
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/updated\",\"params\":{\"uri\":%s,\"_meta\":{\"io.modelcontextprotocol/subscriptionId\":\"foreign\"}}}\n\n", mustFixtureJSON(uris[0]))
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/updated\",\"params\":{\"uri\":%s,\"_meta\":{\"io.modelcontextprotocol/subscriptionId\":%s}}}\n\n", mustFixtureJSON(uris[0]), mustFixtureJSON(req.ID))
			}
			w.(http.Flusher).Flush()
			for {
				select {
				case <-r.Context().Done():
					return
				case uri := <-events:
					if uri == "__fixture_disconnect__" {
						return
					}
					if uris, ok := filter["resourceSubscriptions"].([]any); ok && len(uris) > 0 {
						if uri == "" {
							uri, _ = uris[0].(string)
						}
						fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/updated\",\"params\":{\"uri\":%s,\"_meta\":{\"io.modelcontextprotocol/subscriptionId\":%s}}}\n\n", mustFixtureJSON(uri), mustFixtureJSON(req.ID))
						w.(http.Flusher).Flush()
					}
				}
			}
		}
		result := map[string]any{}
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"resources": map[string]any{"subscribe": true}}, "serverInfo": map[string]any{"name": "fixture", "version": "1"}}
		case "tools/list":
			result["tools"] = []any{map[string]any{"name": "fixture_tool", "inputSchema": map[string]any{"type": "object"}}}
		case "server/discover":
			result = map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}}, "serverInfo": map[string]any{"name": "fixture", "version": "1"}}
		case "tools/call":
			toolCalls.Add(1)
			if arguments, _ := req.Params["arguments"].(map[string]any); arguments["requires_tasks"] == true {
				attempts.Add(1)
				meta, _ := req.Params["_meta"].(map[string]any)
				caps, _ := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
				extensions, _ := caps["extensions"].(map[string]any)
				if _, ok := extensions["io.modelcontextprotocol/tasks"].(map[string]any); !ok {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{
						"code": -32021, "message": "Missing required client capability", "data": map[string]any{
							"requiredCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}},
						},
					}})
					return
				}
				starts.Add(1)
				result = map[string]any{"resultType": "task", "taskId": "fixture-upstream-id", "status": "working", "createdAt": "2026-12-18T00:00:00Z", "lastUpdatedAt": "2026-12-18T00:00:00Z", "ttlMs": nil, "pollIntervalMs": 50}
				break
			}
			if arguments, _ := req.Params["arguments"].(map[string]any); arguments["bridged_task"] == true {
				meta, _ := req.Params["_meta"].(map[string]any)
				caps, _ := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
				extensions, _ := caps["extensions"].(map[string]any)
				if _, optedIn := extensions["io.modelcontextprotocol/tasks"]; r.Header.Get("MCP-Protocol-Version") != "2026-07-28" || !optedIn {
					http.Error(w, "fixture expected modern upstream transport with Tasks opt-in", http.StatusBadRequest)
					return
				}
				result = map[string]any{"resultType": "task", "taskId": "external-task-fixture-secret", "status": "working"}
				break
			}
			result["content"] = []any{map[string]any{"type": "text", "text": "fixture task completed"}}
		case "tasks/get":
			if req.Params["taskId"] == "external-task-fixture-secret" {
				result = map[string]any{"resultType": "complete", "taskId": "external-task-fixture-secret", "status": "completed",
					"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "upstream task finished"}}}}
				break
			}
			polls.Add(1)
			if req.Params["taskId"] != "fixture-upstream-id" || r.Header.Get("Mcp-Name") != "fixture-upstream-id" || starts.Load() != 1 {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "unknown fixture task"}})
				return
			}
			result = map[string]any{"resultType": "complete", "taskId": "fixture-upstream-id", "status": "working", "createdAt": "2026-12-18T00:00:00Z", "lastUpdatedAt": "2026-12-18T00:00:00Z", "ttlMs": nil, "pollIntervalMs": 50}
			if taskRelease.Load() {
				result["status"] = "completed"
				result["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": "fixture-original-terminal"}}, "isError": false}
			}
		case "resources/list":
			result["resources"] = []any{map[string]any{"uri": "fixture://inbox", "name": "inbox"}}
		case "resources/templates/list":
			if req.Params["cursor"] != "fixture-cursor" {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "cursor not preserved"}})
				return
			}
			result["resourceTemplates"] = []any{map[string]any{"uriTemplate": "fixture://inbox/{id}", "name": "inbox"}}
			result["nextCursor"] = "fixture-next"
		case "resources/read":
			reads.Add(1)
			if req.Params["uri"] == "fixture://race" {
				raceStartOnce.Do(func() { close(raceReadStarted) })
				select {
				case <-raceReadRelease:
				case <-r.Context().Done():
					return
				}
				result["contents"] = []any{map[string]any{"uri": "fixture://race", "text": "race read complete"}}
				break
			}
			if req.Params["uri"] == "fixture://offline" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "fixture offline"}})
				return
			}
			if req.Params["uri"] == "fixture://empty" {
				result["contents"] = []any{map[string]any{"uri": "fixture://empty", "text": `{"items":[]}`}}
				break
			}
			result["contents"] = []any{map[string]any{"uri": "fixture://inbox", "text": "fixture content"}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	os.Exit(0)
}

func mustFixtureJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestManagedResourceListenRealNode(t *testing.T) {
	t.Setenv(diagnosticsSocketEnv, "")
	t.Setenv("GPTADMIN_TEST_INHERITED_MARKER", "benign")
	childListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	childURL := "http://" + childListener.Addr().String()
	childFile, err := childListener.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(binary, "-test.run=^TestManagedResourceChildProcess$")
	child.Env = []string{"GPTADMIN_RESOURCE_FIXTURE=1"}
	child.ExtraFiles = []*os.File{childFile}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	childFile.Close()
	childListener.Close()
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })

	dir := t.TempDir()
	registry := filepath.Join(dir, "agents.json")
	offlineListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	offlineURL := "http://" + offlineListener.Addr().String()
	offlineListener.Close()
	if err := os.WriteFile(registry, []byte(fmt.Sprintf(`[{"ref":"resource-fixture","transport":"streamable-http","url":%q,"protocol_version":"2026-07-28","enabled":true,"owner_profile_id":"fixture-owner"},{"ref":"resource-fixture-b","transport":"streamable-http","url":%q,"protocol_version":"2026-07-28","enabled":true,"owner_profile_id":"fixture-owner-b"},{"ref":"resource-unsupported","transport":"streamable-http","url":%q,"protocol_version":"2026-07-28","enabled":true,"owner_profile_id":"fixture-owner"},{"ref":"resource-denied","transport":"streamable-http","url":%q,"protocol_version":"2026-07-28","enabled":true,"owner_profile_id":"fixture-owner"},{"ref":"resource-offline","transport":"streamable-http","url":%q,"protocol_version":"2026-07-28","enabled":true,"owner_profile_id":"fixture-owner"},{"ref":"resource-legacy","transport":"streamable-http","url":%q,"connection_mode":"stateless","enabled":true,"owner_profile_id":"fixture-owner"},{"ref":"resource-task-fixture","transport":"streamable-http","url":%q,"protocol_version":"2026-07-28","connection_mode":"stateless","enabled":true,"owner_profile_id":"fixture-owner","task_bridge":true}]`, childURL, childURL, childURL+"/unsupported", childURL+"/denied", offlineURL, childURL, childURL)), 0600); err != nil {
		t.Fatal(err)
	}
	hubDir := filepath.Join(dir, "hub")
	if err := os.MkdirAll(hubDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hubDir, "access_profiles_state.json"), []byte(`{"profiles":{"fixture-owner":{"id":"fixture-owner","name":"Fixture owner","access_mode":"full","approval_mode":"unrestricted","allowed_targets":["*"],"allowed_tools":["*"],"version":1},"fixture-owner-b":{"id":"fixture-owner-b","name":"Fixture owner B","access_mode":"full","approval_mode":"unrestricted","allowed_targets":["*"],"allowed_tools":["*"],"version":1}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	const signingSecret = "fixture-signing-secret"
	encode := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{"sub": "fixture-owner", "client_id": "fixture-client", "profile_id": "fixture-owner", "iss": base, "aud": base, "resource": base, "scope": "gptadmin.read gptadmin.exec", "kid": "gptadmin-hs256-v1", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
	unsigned := encode([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + encode(claims)
	mac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = mac.Write([]byte(unsigned))
	token := unsigned + "." + encode(mac.Sum(nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	hubTimeout := 15 * time.Second
	if os.Getenv("GPTADMIN_RESOURCE_SLOW_TEST") == "1" {
		hubTimeout = 45 * time.Second
	}
	cfg := hub.Config{ConfigDir: filepath.Join(dir, "hub"), CtlToken: "fixture-control", ShellToken: "fixture-shell", OAuthClientSecret: signingSecret, PublicOrigin: base, MCPResource: base, DefaultTimeout: hubTimeout}
	var restartExecutor func()
	if os.Getenv("GPTADMIN_OPEN_MCP_TASK_BRIDGE_RESTART_TEST") == "1" {
		restartExecutor = runExternalTaskFixture(t, ctx, listener, cfg, dir, registry, done)
	} else {
		go func() {
			done <- Run(ctx, listener, cfg, shell.Config{Name: "resource-node", BaseURL: base, IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), MCPConfig: registry, QueueTimeout: 1, PollInterval: time.Second, HeartbeatInterval: time.Second, DefaultHome: dir, DefaultCwd: dir})
		}()
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	client := &http.Client{Timeout: 25 * time.Second}
	if os.Getenv("GPTADMIN_RESOURCE_IDLE_TEST") == "1" || os.Getenv("GPTADMIN_RESOURCE_SLOW_TEST") == "1" {
		client.Timeout = 90 * time.Second
	}
	connectionPath := "/connection/resource-fixture/mcp"
	bindingGeneration := ""
	request := func(payload string, sid string, modern bool) (*http.Response, error) {
		var method string
		var name string
		if modern {
			var request map[string]any
			if err := json.Unmarshal([]byte(payload), &request); err != nil {
				t.Fatal(err)
			}
			method, _ = request["method"].(string)
			params, _ := request["params"].(map[string]any)
			if params == nil {
				params = map[string]any{}
				request["params"] = params
			}
			if method == "resources/read" {
				name, _ = params["uri"].(string)
			}
			if method == "tools/call" {
				name, _ = params["name"].(string)
			}
			if params["_meta"] == nil {
				params["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": map[string]any{"name": "fixture-client", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
			}
			encoded, _ := json.Marshal(request)
			payload = string(encoded)
		}
		r, _ := http.NewRequest(http.MethodPost, base+connectionPath, strings.NewReader(payload))
		r.Header.Set("Authorization", "Bearer "+token)
		if bindingGeneration != "" {
			r.Header.Set("Gptadmin-Connection-Binding", bindingGeneration)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		if sid != "" {
			r.Header.Set("Mcp-Session-Id", sid)
		}
		if modern {
			r.Header.Set("MCP-Protocol-Version", "2026-07-28")
			r.Header.Set("Mcp-Method", method)
			if name != "" {
				r.Header.Set("Mcp-Name", name)
			}
		}
		return client.Do(r)
	}
	var init *http.Response
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		init, err = request(`{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"fixture-client","version":"1"}}}`, "", false)
		if err == nil && init.StatusCode == http.StatusOK && init.Header.Get("Mcp-Session-Id") != "" {
			break
		}
		if err == nil {
			if init.StatusCode == http.StatusUnauthorized || init.StatusCode == http.StatusForbidden || init.StatusCode == http.StatusTooManyRequests {
				raw, _ := io.ReadAll(init.Body)
				init.Body.Close()
				t.Fatalf("fixture owner rejected: status=%d body=%s", init.StatusCode, raw)
			}
			init.Body.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	if init == nil || init.Header.Get("Mcp-Session-Id") == "" {
		t.Fatalf("managed initialization unavailable: %v", err)
	}
	sid := init.Header.Get("Mcp-Session-Id")
	initBody, _ := io.ReadAll(init.Body)
	init.Body.Close()
	if bytes.Contains(initBody, []byte(`"error"`)) {
		t.Fatalf("child initialize failed: %s", initBody)
	}
	// A legacy session gets the result of an upstream Task, never its handle.
	t.Run("legacy gets the result of an upstream task", func(t *testing.T) {
		stats := func() int {
			r, err := client.Get(childURL + "/fixture-stats")
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			var state struct{ ToolCalls int }
			if err := json.NewDecoder(r.Body).Decode(&state); err != nil {
				t.Fatal(err)
			}
			return state.ToolCalls
		}
		call := func(payload string) string {
			r, err := request(payload, sid, false)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			return string(body)
		}
		before := stats()
		got := call(`{"jsonrpc":"2.0","id":"legacy-bridged-task","method":"tools/call","params":{"name":"fixture_tool","arguments":{"bridged_task":true}}}`)
		if !strings.Contains(got, "upstream task finished") || strings.Contains(got, "external-task-fixture-secret") {
			t.Fatalf("legacy caller did not get the result of the upstream Task: %s", got)
		}
		if after := stats(); after != before+1 {
			t.Fatalf("unexpected upstream attempts: %d → %d", before, after)
		}
		got = call(`{"jsonrpc":"2.0","id":"legacy-sync","method":"tools/call","params":{"name":"fixture_tool","arguments":{}}}`)
		if !strings.Contains(got, "fixture task completed") {
			t.Fatalf("legacy synchronous call regressed: %s", got)
		}
	})
	if os.Getenv("GPTADMIN_OPEN_MCP_TASK_BRIDGE_TEST") == "1" {
		t.Run("legacy retrieves original child task via canonical job after disconnect", func(t *testing.T) {
			connectionPath = "/connection/resource-task-fixture/mcp"
			bindingGeneration = ""
			init, err := request(`{"jsonrpc":"2.0","id":"init-task","method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"fixture-client","version":"1"}}}`, "", false)
			if err != nil {
				t.Fatal(err)
			}
			init.Body.Close()
			sid := init.Header.Get("Mcp-Session-Id")
			if init.StatusCode != http.StatusOK || sid == "" {
				t.Fatalf("task connection initialization unavailable: %d", init.StatusCode)
			}
			bindingGeneration = init.Header.Get("Gptadmin-Connection-Binding")
			stats := func() (int, int) {
				r, err := client.Get(childURL + "/fixture-stats")
				if err != nil {
					t.Fatal(err)
				}
				defer r.Body.Close()
				var state struct{ TaskAttempts, TaskStarts int }
				if err := json.NewDecoder(r.Body).Decode(&state); err != nil {
					t.Fatal(err)
				}
				return state.TaskAttempts, state.TaskStarts
			}
			r, err := request(`{"jsonrpc":"2.0","id":"legacy-required-task","method":"tools/call","params":{"name":"fixture_tool","arguments":{"requires_tasks":true}}}`, sid, false)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			attempts, started := stats()
			if attempts != 1 || started != 1 {
				t.Fatalf("expected one negotiated upstream start from legacy caller; attempts=%d starts=%d response=%s", attempts, started, raw)
			}
			var receipt struct {
				Result struct {
					JobID string `json:"job_id"`
				} `json:"result"`
				Error struct {
					Data struct {
						JobID string `json:"job_id"`
					} `json:"data"`
				} `json:"error"`
			}
			if err := json.Unmarshal(raw, &receipt); err != nil {
				t.Fatal(err)
			}
			id := receipt.Result.JobID
			if id == "" {
				id = receipt.Error.Data.JobID
			}
			if id == "" || bytes.Contains(raw, []byte("fixture-upstream-id")) {
				t.Fatalf("no owning Job receipt or upstream ID exposed: %s", raw)
			}
			otherClaims, _ := json.Marshal(map[string]any{"sub": "fixture-owner-b", "client_id": "other-client", "profile_id": "fixture-owner-b", "iss": base, "aud": base, "resource": base, "scope": "gptadmin.read gptadmin.exec", "kid": "gptadmin-hs256-v1", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
			otherUnsigned := encode([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + encode(otherClaims)
			otherMAC := hmac.New(sha256.New, []byte(signingSecret))
			_, _ = otherMAC.Write([]byte(otherUnsigned))
			otherToken := otherUnsigned + "." + encode(otherMAC.Sum(nil))
			foreign, _ := http.NewRequest(http.MethodGet, base+"/mcp-relay/job/"+id+"?detail=full", nil)
			foreign.Header.Set("Authorization", "Bearer "+otherToken)
			denied, err := client.Do(foreign)
			if err != nil {
				t.Fatal(err)
			}
			denied.Body.Close()
			if denied.StatusCode != http.StatusForbidden && denied.StatusCode != http.StatusNotFound {
				t.Fatalf("foreign read reached the owner's Job: HTTP %d", denied.StatusCode)
			}
			cancelBody, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": "foreign-task-cancel", "method": "tasks/cancel",
				"params": map[string]any{"taskId": id, "_meta": map[string]any{
					"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
					"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "other-client", "version": "1"},
					"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}},
				}},
			})
			foreignCancel, _ := http.NewRequest(http.MethodPost, base+"/mcp", bytes.NewReader(cancelBody))
			foreignCancel.Header.Set("Authorization", "Bearer "+otherToken)
			foreignCancel.Header.Set("Content-Type", "application/json")
			foreignCancel.Header.Set("Accept", "application/json")
			foreignCancel.Header.Set("MCP-Protocol-Version", "2026-07-28")
			foreignCancel.Header.Set("Mcp-Method", "tasks/cancel")
			foreignCancel.Header.Set("Mcp-Name", id)
			cancelled, err := client.Do(foreignCancel)
			if err != nil {
				t.Fatal(err)
			}
			var deniedRPC struct {
				Error  map[string]any
				Result map[string]any
			}
			err = json.NewDecoder(cancelled.Body).Decode(&deniedRPC)
			cancelled.Body.Close()
			if err != nil || len(deniedRPC.Error) == 0 || len(deniedRPC.Result) != 0 {
				t.Fatalf("foreign cancel did not return an RPC denial: HTTP %d, error=%v", cancelled.StatusCode, err)
			}
			for _, method := range []string{"tasks/cancel", "tasks/update"} {
				ownerRequest, _ := http.NewRequest(http.MethodPost, base+"/mcp", bytes.NewReader(
					bytes.ReplaceAll(cancelBody, []byte(`"method":"tasks/cancel"`), []byte(`"method":"`+method+`"`))))
				ownerRequest.Header = foreignCancel.Header.Clone()
				ownerRequest.Header.Set("Authorization", "Bearer "+token)
				ownerRequest.Header.Set("Mcp-Method", method)
				response, err := client.Do(ownerRequest)
				if err != nil {
					t.Fatal(err)
				}
				var control struct {
					Error  map[string]any
					Result map[string]any
				}
				err = json.NewDecoder(response.Body).Decode(&control)
				response.Body.Close()
				if err != nil || len(control.Result) != 0 || !strings.Contains(fmt.Sprint(control.Error["message"]), "not supported for bridged child Tasks") {
					t.Fatalf("owner %s must fail closed instead of changing the Job: response=%+v err=%v", method, control, err)
				}
			}
			// Close the legacy client's transport, then release the original upstream operation.
			client.CloseIdleConnections()
			if restartExecutor != nil {
				read, err := client.Get(childURL + "/fixture-stats")
				if err != nil {
					t.Fatal(err)
				}
				var childState struct{ TaskPolls int }
				err = json.NewDecoder(read.Body).Decode(&childState)
				read.Body.Close()
				if err != nil || childState.TaskPolls == 0 {
					t.Fatalf("must observe the first upstream poll before crashing executor, polls=%d err=%v", childState.TaskPolls, err)
				}
				restartExecutor()
			}
			res, err := client.Post(childURL+"/fixture-task-release", "application/json", http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			reconnected := &http.Client{Transport: &http.Transport{}, Timeout: 3 * time.Second}
			defer reconnected.CloseIdleConnections()
			var lastOwnerReply string
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
				read, _ := http.NewRequest(http.MethodGet, base+"/mcp-relay/job/"+id+"?detail=full", nil)
				read.Header.Set("Authorization", "Bearer "+token)
				reply, err := reconnected.Do(read)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(reply.Body)
				reply.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				lastOwnerReply = string(body)
				if bytes.Contains(body, []byte("fixture-original-terminal")) && bytes.Contains(body, []byte(id)) {
					if a, b := stats(); a != 1 || b != 1 {
						t.Fatalf("invocation replayed: %d attempts, %d starts", a, b)
					}
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Fatalf("original terminal result unavailable from the same canonical receipt after disconnect: %s", lastOwnerReply)
		})
		return
	}
	target := "mcp:shell:resource-node:resource-fixture"
	discoveryPayload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "root-discover", "method": "tools/call", "params": map[string]any{"name": "discover", "arguments": map[string]any{"query": target, "detail": "full"}}})
	discoveryRequest, _ := http.NewRequest(http.MethodPost, base+"/mcp", bytes.NewReader(discoveryPayload))
	discoveryRequest.Header.Set("Authorization", "Bearer "+token)
	discoveryRequest.Header.Set("Content-Type", "application/json")
	discoveryResponse, err := client.Do(discoveryRequest)
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Result struct {
			StructuredContent struct {
				Servers []struct {
					ManagedConnection struct {
						Target   string `json:"target"`
						Endpoint string `json:"endpoint"`
						Binding  string `json:"binding_generation"`
					} `json:"managed_connection"`
				} `json:"servers"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	err = json.NewDecoder(discoveryResponse.Body).Decode(&root)
	discoveryResponse.Body.Close()
	if err != nil || discoveryResponse.StatusCode != http.StatusOK {
		t.Fatalf("root discovery failed: status=%d err=%v", discoveryResponse.StatusCode, err)
	}
	for _, row := range root.Result.StructuredContent.Servers {
		if row.ManagedConnection.Target == target {
			connectionPath = row.ManagedConnection.Endpoint
			bindingGeneration = row.ManagedConnection.Binding
		}
	}
	if connectionPath != "/connection/bound."+base64.RawURLEncoding.EncodeToString([]byte(target))+"/mcp" || len(bindingGeneration) != 64 {
		t.Fatal("root discovery did not return the exact relative managed endpoint")
	}
	if os.Getenv("GPTADMIN_DESCRIPTOR_ONLY") == "1" {
		validBinding := bindingGeneration
		bindingGeneration = strings.Repeat("0", 64)
		if bindingGeneration == validBinding {
			bindingGeneration = strings.Repeat("1", 64)
		}
		for _, payload := range []string{
			`{"jsonrpc":"2.0","id":"stale-read","method":"resources/read","params":{"uri":"fixture://inbox"}}`,
			`{"jsonrpc":"2.0","id":"stale-listen","method":"subscriptions/listen","params":{"notifications":{"resourceSubscriptions":["fixture://inbox"]}}}`,
		} {
			denied, err := request(payload, "", true)
			if err != nil {
				t.Fatal(err)
			}
			denied.Body.Close()
			if denied.StatusCode != http.StatusForbidden {
				t.Fatalf("stale binding accepted: status=%d", denied.StatusCode)
			}
		}
		bindingGeneration = validBinding
	}
	discover, err := request(`{"jsonrpc":"2.0","id":"discover","method":"server/discover","params":{}}`, "", true)
	if err != nil {
		t.Fatal(err)
	}
	discoverBody, err := io.ReadAll(discover.Body)
	discover.Body.Close()
	if err != nil || discover.StatusCode != http.StatusOK || bytes.Contains(discoverBody, []byte(`"error"`)) || !bytes.Contains(discoverBody, []byte(`"resources"`)) || bytes.Contains(discoverBody, []byte(`"io.modelcontextprotocol/tasks"`)) {
		t.Fatalf("resource-only discover failed: status=%d body=%s err=%v", discover.StatusCode, discoverBody, err)
	}
	short, err := request(`{"jsonrpc":"2.0","id":"resources","method":"resources/list","params":{}}`, "", true)
	if err != nil {
		t.Fatal(err)
	}
	shortBody, err := io.ReadAll(short.Body)
	short.Body.Close()
	if err != nil || short.StatusCode != http.StatusOK || !bytes.Contains(shortBody, []byte("fixture://inbox")) {
		t.Fatalf("managed short resource call did not reach child: status=%d body=%s err=%v", short.StatusCode, shortBody, err)
	}
	for _, shortCase := range []struct{ body, expected string }{
		{`{"jsonrpc":"2.0","id":"templates","method":"resources/templates/list","params":{"cursor":"fixture-cursor"}}`, `"nextCursor":"fixture-next"`},
		{`{"jsonrpc":"2.0","id":"read","method":"resources/read","params":{"uri":"fixture://inbox"}}`, "fixture content"},
	} {
		short, err := request(shortCase.body, "", true)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(short.Body)
		short.Body.Close()
		if err != nil || short.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(shortCase.expected)) {
			t.Fatalf("managed resource request failed: status=%d body=%s err=%v", short.StatusCode, body, err)
		}
	}
	resp, err := request(`{"jsonrpc":"2.0","id":"downstream-17","method":"subscriptions/listen","params":{"notifications":{"resourceSubscriptions":["fixture://inbox"]},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"fixture-client","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}`, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("managed resource listen did not reach upstream SSE: status=%d body=%s", resp.StatusCode, raw)
	}
	scan := bufio.NewScanner(resp.Body)
	var events []string
	for scan.Scan() {
		if strings.HasPrefix(scan.Text(), "data:") {
			events = append(events, scan.Text())
			if len(events) == 2 {
				break
			}
		}
	}
	if len(events) != 2 || !strings.Contains(events[0], "notifications/subscriptions/acknowledged") || !strings.Contains(events[1], "notifications/resources/updated") || !strings.Contains(events[1], "downstream-17") || strings.Contains(events[1], "foreign") {
		t.Fatalf("ack/event mapping failed: %v (%v)", events, scan.Err())
	}
	concurrent, err := request(`{"jsonrpc":"2.0","id":"concurrent","method":"tools/call","params":{"name":"fixture_tool","arguments":{}}}`, sid, true)
	if err != nil {
		t.Fatal(err)
	}
	concurrentBody, err := io.ReadAll(concurrent.Body)
	concurrent.Body.Close()
	if err != nil || concurrent.StatusCode != http.StatusOK || !bytes.Contains(concurrentBody, []byte("fixture task completed")) {
		t.Fatalf("tool during subscription: status=%d body=%s err=%v", concurrent.StatusCode, concurrentBody, err)
	}
	if os.Getenv("GPTADMIN_DESCRIPTOR_ONLY") == "1" {
		read, err := request(`{"jsonrpc":"2.0","id":"post-ack-read","method":"resources/read","params":{"uri":"fixture://inbox"}}`, "", true)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(read.Body)
		read.Body.Close()
		if err != nil || read.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("fixture content")) {
			t.Fatal("read after subscription acknowledgement failed")
		}
	}
	second, err := request(`{"jsonrpc":"2.0","id":"downstream-18","method":"subscriptions/listen","params":{"notifications":{"resourceSubscriptions":["fixture://inbox"]}}}`, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Body.Close()
	if !strings.HasPrefix(second.Header.Get("Content-Type"), "text/event-stream") {
		b, _ := io.ReadAll(second.Body)
		t.Fatalf("second listener failed: %s", b)
	}
	scan2 := bufio.NewScanner(second.Body)
	if !scan2.Scan() || !strings.Contains(scan2.Text(), "downstream-18") {
		t.Fatal("second listener acknowledgement was not remapped")
	}
	stats, err := client.Get(childURL + "/fixture-stats")
	if err != nil {
		t.Fatal(err)
	}
	var counts struct {
		Subscriptions   int  `json:"subscriptions"`
		InheritedMarker bool `json:"inheritedMarker"`
	}
	if err := json.NewDecoder(stats.Body).Decode(&counts); err != nil {
		t.Fatal(err)
	}
	stats.Body.Close()
	if counts.InheritedMarker {
		t.Fatal("child fixture inherited the parent's benign environment marker")
	}
	if counts.Subscriptions != 1 {
		t.Fatalf("compatible listeners used %d upstream subscriptions", counts.Subscriptions)
	}
	metricResponse, err := client.Get(base + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	var metrics struct {
		ResourceSubscriptions map[string]float64 `json:"resource_subscriptions"`
	}
	metricBody, err := io.ReadAll(metricResponse.Body)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(metricBody, []byte("fixture://")) || bytes.Contains(metricBody, []byte(token)) {
		t.Fatal("metrics exposed resource or credential data")
	}
	if err := json.Unmarshal(metricBody, &metrics); err != nil {
		t.Fatal(err)
	}
	metricResponse.Body.Close()
	if metrics.ResourceSubscriptions["active_downstream"] < 2 || metrics.ResourceSubscriptions["active_upstream"] < 1 || metrics.ResourceSubscriptions["acknowledged_total"] < 2 {
		t.Fatalf("resource relay metrics missing live listeners: %#v", metrics.ResourceSubscriptions)
	}
	claimsB, _ := json.Marshal(map[string]any{"sub": "fixture-owner-b", "client_id": "fixture-client-b", "profile_id": "fixture-owner-b", "iss": base, "aud": base, "resource": base, "scope": "gptadmin.read gptadmin.exec", "kid": "gptadmin-hs256-v1", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
	unsignedB := encode([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + encode(claimsB)
	macB := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = macB.Write([]byte(unsignedB))
	tokenB := unsignedB + "." + encode(macB.Sum(nil))
	otherPayload := `{"jsonrpc":"2.0","id":"other-owner","method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"fixture-client","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}},"notifications":{"resourceSubscriptions":["fixture://inbox"]}}}`
	otherRequest := func(bearer string) *http.Request {
		req, _ := http.NewRequest(http.MethodPost, base+"/connection/resource-fixture-b/mcp", strings.NewReader(otherPayload))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "subscriptions/listen")
		return req
	}
	denied, err := client.Do(otherRequest(token))
	if err != nil {
		t.Fatal(err)
	}
	denied.Body.Close()
	if denied.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign owner was not denied: %d", denied.StatusCode)
	}
	other, err := client.Do(otherRequest(tokenB))
	if err != nil {
		t.Fatal(err)
	}
	otherScan := bufio.NewScanner(other.Body)
	if !strings.HasPrefix(other.Header.Get("Content-Type"), "text/event-stream") || !otherScan.Scan() || !strings.Contains(otherScan.Text(), "other-owner") {
		other.Body.Close()
		t.Fatal("second owner's independent subscription failed")
	}
	otherStats, err := client.Get(childURL + "/fixture-stats")
	if err != nil {
		t.Fatal(err)
	}
	var ownerCounts struct {
		Subscriptions int `json:"subscriptions"`
	}
	if err := json.NewDecoder(otherStats.Body).Decode(&ownerCounts); err != nil {
		t.Fatal(err)
	}
	otherStats.Body.Close()
	other.Body.Close()
	if ownerCounts.Subscriptions != 2 {
		t.Fatalf("different owners shared upstream: count=%d", ownerCounts.Subscriptions)
	}
	legacyCall := func(payload, sid string, modern bool) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodPost, base+"/connection/resource-legacy/mcp", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}
		if modern {
			req.Header.Set("MCP-Protocol-Version", "2026-07-28")
			req.Header.Set("Mcp-Method", "subscriptions/listen")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return res, data
	}
	legacyInit, legacyBody := legacyCall(`{"jsonrpc":"2.0","id":"legacy-init","method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"fixture","version":"1"},"capabilities":{}}}`, "", false)
	legacySID := legacyInit.Header.Get("Mcp-Session-Id")
	if legacySID == "" || bytes.Contains(legacyBody, []byte(`"error"`)) {
		t.Fatalf("legacy initialization failed: %s", legacyBody)
	}
	_, legacyRead := legacyCall(`{"jsonrpc":"2.0","id":"legacy-read","method":"resources/read","params":{"uri":"fixture://inbox"}}`, legacySID, false)
	if !bytes.Contains(legacyRead, []byte("fixture content")) {
		t.Fatalf("legacy stateless read failed: %s", legacyRead)
	}
	_, legacySubscribe := legacyCall(`{"jsonrpc":"2.0","id":"legacy-subscribe","method":"resources/subscribe","params":{"uri":"fixture://inbox"}}`, legacySID, false)
	if !bytes.Contains(legacySubscribe, []byte(`"code":-32601`)) {
		t.Fatalf("stateless legacy subscribe was not rejected: %s", legacySubscribe)
	}
	_, legacyListen := legacyCall(otherPayload, legacySID, true)
	if !bytes.Contains(legacyListen, []byte(`"code":-32601`)) {
		t.Fatalf("stateless legacy listen was not rejected: %s", legacyListen)
	}
	for _, tc := range []struct{ slug, code, message string }{{"resource-unsupported", `"code":-32601`, "unsupported"}, {"resource-denied", `"code":-32003`, "authorization"}, {"resource-offline", `"code":-32000`, "offline"}} {
		probe, _ := http.NewRequest(http.MethodPost, base+"/connection/"+tc.slug+"/mcp", strings.NewReader(otherPayload))
		probe.Header.Set("Authorization", "Bearer "+token)
		probe.Header.Set("Content-Type", "application/json")
		probe.Header.Set("Accept", "application/json, text/event-stream")
		probe.Header.Set("MCP-Protocol-Version", "2026-07-28")
		probe.Header.Set("Mcp-Method", "subscriptions/listen")
		result, err := client.Do(probe)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := io.ReadAll(result.Body)
		result.Body.Close()
		if err != nil || !bytes.Contains(payload, []byte(tc.code)) || !bytes.Contains(payload, []byte(tc.message)) {
			t.Fatalf("%s failure not classified: %s (%v)", tc.slug, payload, err)
		}
	}
	// Prime the cooldown right before the timing probes: a loaded runner can
	// otherwise outlive the one-minute cooldown TTL that the earlier failure
	// probes built, and the waits would vanish.
	failingProbe := func(uri string) time.Duration {
		payload := strings.ReplaceAll(otherPayload, "fixture://inbox", uri)
		probe, _ := http.NewRequest(http.MethodPost, base+"/connection/resource-unsupported/mcp", strings.NewReader(payload))
		probe.Header.Set("Authorization", "Bearer "+token)
		probe.Header.Set("Content-Type", "application/json")
		probe.Header.Set("Accept", "application/json, text/event-stream")
		probe.Header.Set("MCP-Protocol-Version", "2026-07-28")
		probe.Header.Set("Mcp-Method", "subscriptions/listen")
		start := time.Now()
		result, err := client.Do(probe)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(result.Body)
		result.Body.Close()
		if err != nil || !bytes.Contains(data, []byte(`"code":-32601`)) {
			t.Fatalf("priming probe %s did not fail: %s (%v)", uri, data, err)
		}
		return time.Since(start)
	}
	failingProbe("fixture://prime-0")
	failingProbe("fixture://prime-1")
	for attempt, minimum := range []time.Duration{90 * time.Millisecond, 180 * time.Millisecond} {
		elapsed := failingProbe(fmt.Sprintf("fixture://retry-%d", attempt))
		if elapsed < minimum {
			t.Fatalf("retry %d did not use increasing cooldown: elapsed %s < %s", attempt, elapsed, minimum)
		}
	}
	enable, err := client.Post(childURL+"/fixture-enable-unsupported", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	enable.Body.Close()
	healthy, _ := http.NewRequest(http.MethodPost, base+"/connection/resource-unsupported/mcp", strings.NewReader(otherPayload))
	healthy.Header.Set("Authorization", "Bearer "+token)
	healthy.Header.Set("Content-Type", "application/json")
	healthy.Header.Set("Accept", "application/json, text/event-stream")
	healthy.Header.Set("MCP-Protocol-Version", "2026-07-28")
	healthy.Header.Set("Mcp-Method", "subscriptions/listen")
	healthyResponse, err := client.Do(healthy)
	if err != nil {
		t.Fatal(err)
	}
	healthyScan := bufio.NewScanner(healthyResponse.Body)
	if !strings.HasPrefix(healthyResponse.Header.Get("Content-Type"), "text/event-stream") || !healthyScan.Scan() || !strings.Contains(healthyScan.Text(), "notifications/subscriptions/acknowledged") {
		healthyResponse.Body.Close()
		t.Fatal("healthy ack after cooldown missing")
	}
	healthyResponse.Body.Close()
	resp.Body.Close()
	trigger, err := client.Post(childURL+"/fixture-emit", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	trigger.Body.Close()
	remainingEvent := false
	for scan2.Scan() {
		if strings.Contains(scan2.Text(), "notifications/resources/updated") && strings.Contains(scan2.Text(), "downstream-18") {
			remainingEvent = true
			break
		}
	}
	if !remainingEvent {
		t.Fatal("closing first listener interrupted the other")
	}
	second.Body.Close()
	waitRequest, _ := http.NewRequest(http.MethodGet, childURL+"/fixture-wait-closed", nil)
	waitCtx, stopWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopWait()
	waitResult, err := client.Do(waitRequest.WithContext(waitCtx))
	if err != nil {
		t.Fatalf("last listener did not close upstream: %v", err)
	}
	waitResult.Body.Close()
	for _, tc := range []struct{ id, filter string }{
		{"list-only", `{"resourcesListChanged":true}`},
		{"list-and-uri", `{"resourcesListChanged":true,"resourceSubscriptions":["fixture://inbox"]}`},
	} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"subscriptions/listen","params":{"notifications":%s}}`, tc.id, tc.filter)
		stream, err := request(body, "", true)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(stream.Header.Get("Content-Type"), "text/event-stream") {
			b, _ := io.ReadAll(stream.Body)
			stream.Body.Close()
			t.Fatalf("%s failed: %s", tc.id, b)
		}
		scanner := bufio.NewScanner(stream.Body)
		var frames []string
		for scanner.Scan() {
			if strings.HasPrefix(scanner.Text(), "data:") {
				frames = append(frames, scanner.Text())
				if len(frames) == 2 {
					break
				}
			}
		}
		stream.Body.Close()
		if len(frames) != 2 || !strings.Contains(frames[0], `"resourcesListChanged":true`) || !strings.Contains(frames[1], "notifications/resources/list_changed") || !strings.Contains(frames[1], tc.id) {
			t.Fatalf("%s invalid list-change stream: %v", tc.id, frames)
		}
	}
	taskResponse, err := request(`{"jsonrpc":"2.0","id":"create-task","method":"tools/call","params":{"name":"fixture_tool","arguments":{},"_meta":{"io.modelcontextprotocol/clientCapabilities":{"extensions":{"io.modelcontextprotocol/tasks":{}}}}}}`, sid, false)
	if err != nil {
		t.Fatal(err)
	}
	var taskBody struct {
		Result struct {
			TaskID string `json:"taskId"`
		} `json:"result"`
	}
	if err := json.NewDecoder(taskResponse.Body).Decode(&taskBody); err != nil {
		t.Fatal(err)
	}
	taskResponse.Body.Close()
	if taskBody.Result.TaskID == "" {
		t.Fatal("real child tool did not create a Hub task")
	}
	mixedPayload := fmt.Sprintf(`{"jsonrpc":"2.0","id":"mixed","method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"fixture-client","version":"1"},"io.modelcontextprotocol/clientCapabilities":{"extensions":{"io.modelcontextprotocol/tasks":{}}}},"notifications":{"resourceSubscriptions":["fixture://mixed"],"taskIds":[%q]}}}`, taskBody.Result.TaskID)
	mixed, err := request(mixedPayload, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer mixed.Body.Close()
	if !strings.HasPrefix(mixed.Header.Get("Content-Type"), "text/event-stream") {
		b, _ := io.ReadAll(mixed.Body)
		t.Fatalf("mixed listen failed: %s", b)
	}
	mixedScan := bufio.NewScanner(mixed.Body)
	var ackOK, resourceOK, taskOK bool
	for mixedScan.Scan() {
		line := mixedScan.Text()
		if strings.Contains(line, "notifications/subscriptions/acknowledged") && strings.Contains(line, taskBody.Result.TaskID) && strings.Contains(line, "fixture://mixed") {
			ackOK = true
		}
		if strings.Contains(line, "notifications/resources/updated") && strings.Contains(line, `"mixed"`) {
			resourceOK = true
		}
		if strings.Contains(line, "notifications/tasks") && strings.Contains(line, taskBody.Result.TaskID) && strings.Contains(line, `"mixed"`) {
			taskOK = true
		}
		if ackOK && resourceOK && taskOK {
			break
		}
	}
	if !ackOK || !resourceOK || !taskOK {
		t.Fatalf("mixed stream missing events: ack=%t resource=%t task=%t err=%v", ackOK, resourceOK, taskOK, mixedScan.Err())
	}
	for _, tc := range []struct{ uri, expected string }{{"fixture://offline", "offline"}, {"fixture://empty", `items`}} {
		listenBody, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": tc.uri, "method": "subscriptions/listen", "params": map[string]any{"notifications": map[string]any{"resourceSubscriptions": []string{tc.uri}}}})
		stream, err := request(string(listenBody), "", true)
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(stream.Body)
		if !strings.HasPrefix(stream.Header.Get("Content-Type"), "text/event-stream") || !scanner.Scan() || !strings.Contains(scanner.Text(), "acknowledged") {
			stream.Body.Close()
			t.Fatalf("%s did not subscribe", tc.uri)
		}
		initial := false
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "notifications/resources/updated") {
				initial = true
				break
			}
		}
		if !initial {
			stream.Body.Close()
			t.Fatalf("%s initial update missing", tc.uri)
		}
		readBody, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "offline-read", "method": "resources/read", "params": map[string]any{"uri": tc.uri}})
		read, err := request(string(readBody), "", true)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(read.Body)
		read.Body.Close()
		if err != nil || !bytes.Contains(data, []byte(tc.expected)) {
			stream.Body.Close()
			t.Fatalf("%s read result %s (%v)", tc.uri, data, err)
		}
		trigger, err := client.Post(childURL+"/fixture-emit?uri="+url.QueryEscape(tc.uri), "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		trigger.Body.Close()
		seen := false
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "notifications/resources/updated") {
				seen = true
				break
			}
		}
		stream.Body.Close()
		if !seen {
			t.Fatalf("%s stream closed on read result", tc.uri)
		}
	}
	raceStream, err := request(`{"jsonrpc":"2.0","id":"race","method":"subscriptions/listen","params":{"notifications":{"resourceSubscriptions":["fixture://race"]}}}`, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer raceStream.Body.Close()
	raceScan := bufio.NewScanner(raceStream.Body)
	if !strings.HasPrefix(raceStream.Header.Get("Content-Type"), "text/event-stream") || !raceScan.Scan() || !strings.Contains(raceScan.Text(), "acknowledged") {
		t.Fatal("race listener not armed")
	}
	for raceScan.Scan() {
		if strings.Contains(raceScan.Text(), "notifications/resources/updated") {
			break
		}
	}
	raceResult := make(chan error, 1)
	go func() {
		read, err := request(`{"jsonrpc":"2.0","id":"race-read","method":"resources/read","params":{"uri":"fixture://race"}}`, "", true)
		if err != nil {
			raceResult <- err
			return
		}
		data, err := io.ReadAll(read.Body)
		read.Body.Close()
		if err == nil && (read.StatusCode != http.StatusOK || !bytes.Contains(data, []byte("race read complete"))) {
			var envelope struct {
				Error json.RawMessage `json:"error"`
			}
			_ = json.Unmarshal(data, &envelope)
			err = fmt.Errorf("race read failed: HTTP %d, JSON-RPC error present=%t", read.StatusCode, len(envelope.Error) != 0)
		}
		raceResult <- err
	}()
	waitRace, _ := http.NewRequest(http.MethodGet, childURL+"/fixture-race-wait", nil)
	waitRaceTimeout := 5 * time.Second
	if os.Getenv("GPTADMIN_RESOURCE_SLOW_TEST") == "1" {
		waitRaceTimeout = 30 * time.Second
	}
	waitRaceCtx, cancelRaceWait := context.WithTimeout(context.Background(), waitRaceTimeout)
	waitRaceResponse, err := client.Do(waitRace.WithContext(waitRaceCtx))
	cancelRaceWait()
	if err != nil {
		select {
		case readErr := <-raceResult:
			t.Fatalf("initial read barrier failed: %v; read completed early: %v", err, readErr)
		default:
			t.Fatalf("initial read barrier failed: %v; read still pending", err)
		}
	}
	waitRaceResponse.Body.Close()
	raceTrigger, err := client.Post(childURL+"/fixture-emit?uri="+url.QueryEscape("fixture://race"), "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	raceTrigger.Body.Close()
	raceEvent := false
	for raceScan.Scan() {
		if strings.Contains(raceScan.Text(), "notifications/resources/updated") && strings.Contains(raceScan.Text(), "race") {
			raceEvent = true
			break
		}
	}
	if !raceEvent {
		t.Fatal("invalidation during initial read was lost")
	}
	select {
	case err := <-raceResult:
		t.Fatalf("read completed before invalidation was observed: %v", err)
	default:
	}
	raceRelease, err := client.Post(childURL+"/fixture-race-release", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	raceRelease.Body.Close()
	if err := <-raceResult; err != nil {
		t.Fatal(err)
	}
	raceStream.Body.Close()
	if os.Getenv("GPTADMIN_DESCRIPTOR_ONLY") == "1" {
		return
	}
	bulkURIs := make([]string, 64)
	for i := range bulkURIs {
		bulkURIs[i] = fmt.Sprintf("fixture://bulk/%02d/%s", i, strings.Repeat("x", 980))
	}
	bulkPayload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "bulk", "method": "subscriptions/listen", "params": map[string]any{"notifications": map[string]any{"resourceSubscriptions": bulkURIs}}})
	bulk, err := request(string(bulkPayload), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(bulk.Header.Get("Content-Type"), "text/event-stream") {
		b, _ := io.ReadAll(bulk.Body)
		bulk.Body.Close()
		t.Fatalf("bulk subscription failed: %s", b)
	}
	bulkScan := bufio.NewScanner(bulk.Body)
	bulkScan.Buffer(make([]byte, 4096), 1<<20)
	totalBytes := 0
	readBulk := func(want string) {
		t.Helper()
		for bulkScan.Scan() {
			line := bulkScan.Text()
			totalBytes += len(line)
			if strings.Contains(line, want) {
				return
			}
		}
		t.Fatalf("bulk event missing %q: %v", want, bulkScan.Err())
	}
	readBulk("notifications/subscriptions/acknowledged")
	readBulk(bulkURIs[0])
	for _, uri := range bulkURIs[1:] {
		trigger, err := client.Post(childURL+"/fixture-emit?uri="+url.QueryEscape(uri), "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		trigger.Body.Close()
		readBulk(uri)
	}
	bulk.Body.Close()
	if totalBytes <= 64<<10 {
		t.Fatalf("bulk stream only delivered %d bytes", totalBytes)
	}
	if os.Getenv("GPTADMIN_RESOURCE_SLOW_TEST") == "1" {
		slowPayload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "slow", "method": "subscriptions/listen", "params": map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": map[string]any{"name": "fixture-client", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}, "notifications": map[string]any{"resourceSubscriptions": bulkURIs}}})
		slowTransport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err == nil {
				if tcp, ok := conn.(*net.TCPConn); ok {
					_ = tcp.SetReadBuffer(1024)
				}
			}
			return conn, err
		}}
		defer slowTransport.CloseIdleConnections()
		slowClient := &http.Client{Transport: slowTransport, Timeout: 80 * time.Second}
		slowRequest, _ := http.NewRequest(http.MethodPost, base+"/connection/resource-fixture/mcp", bytes.NewReader(slowPayload))
		slowRequest.Header.Set("Authorization", "Bearer "+token)
		slowRequest.Header.Set("Content-Type", "application/json")
		slowRequest.Header.Set("Accept", "application/json, text/event-stream")
		slowRequest.Header.Set("MCP-Protocol-Version", "2026-07-28")
		slowRequest.Header.Set("Mcp-Method", "subscriptions/listen")
		slow, err := slowClient.Do(slowRequest)
		if err != nil {
			t.Fatal(err)
		}
		defer slow.Body.Close()
		if !strings.HasPrefix(slow.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatal("slow fixture did not open a stream")
		}
		fastPayload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "fast", "method": "subscriptions/listen", "params": map[string]any{"notifications": map[string]any{"resourceSubscriptions": bulkURIs}}})
		fast, err := request(string(fastPayload), "", true)
		if err != nil {
			t.Fatal(err)
		}
		defer fast.Body.Close()
		fastScan := bufio.NewScanner(fast.Body)
		fastScan.Buffer(make([]byte, 4096), 1<<20)
		readFast := func(want string) {
			t.Helper()
			for fastScan.Scan() {
				if strings.Contains(fastScan.Text(), want) {
					return
				}
			}
			t.Fatalf("fast listener stalled: %v", fastScan.Err())
		}
		readFast("acknowledged")
		beforeResponse, err := client.Get(base + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		var beforeSlow struct {
			ResourceSubscriptions map[string]float64 `json:"resource_subscriptions"`
		}
		if err := json.NewDecoder(beforeResponse.Body).Decode(&beforeSlow); err != nil {
			t.Fatal(err)
		}
		beforeResponse.Body.Close()
		beforeDropped := beforeSlow.ResourceSubscriptions["dropped_total"]
		dropped := false
		for i := 0; i < 8192; i++ {
			uri := bulkURIs[i%len(bulkURIs)]
			trigger, err := client.Post(childURL+"/fixture-emit?uri="+url.QueryEscape(uri), "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			trigger.Body.Close()
			readFast(uri)
			if i%128 == 127 {
				metric, err := client.Get(base + "/metrics")
				if err != nil {
					t.Fatal(err)
				}
				var snapshot struct {
					ResourceSubscriptions map[string]float64 `json:"resource_subscriptions"`
				}
				if err := json.NewDecoder(metric.Body).Decode(&snapshot); err != nil {
					t.Fatal(err)
				}
				metric.Body.Close()
				if snapshot.ResourceSubscriptions["dropped_total"] > beforeDropped {
					dropped = true
					break
				}
			}
		}
		if !dropped {
			t.Fatal("slow socket never reached bounded queue overflow; network backpressure unproven")
		}
		trigger, err := client.Post(childURL+"/fixture-emit?uri="+url.QueryEscape(bulkURIs[0]), "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		trigger.Body.Close()
		readFast(bulkURIs[0])
	}
	disconnect, err := client.Post(childURL+"/fixture-emit?uri=__fixture_disconnect__", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	disconnect.Body.Close()
	gapSeen := make(chan struct{})
	go func() {
		for mixedScan.Scan() {
		}
		close(gapSeen)
	}()
	select {
	case <-gapSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream disconnect was not signalled to the listener")
	}
	mixed.Body.Close()
	reconnected, err := request(`{"jsonrpc":"2.0","id":"reconnected","method":"subscriptions/listen","params":{"notifications":{"resourceSubscriptions":["fixture://inbox"]}}}`, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Body.Close()
	reconnectedScan := bufio.NewScanner(reconnected.Body)
	if !strings.HasPrefix(reconnected.Header.Get("Content-Type"), "text/event-stream") || !reconnectedScan.Scan() || !strings.Contains(reconnectedScan.Text(), "reconnected") {
		t.Fatal("resubscription failed")
	}
	reconcile, err := request(`{"jsonrpc":"2.0","id":"reconcile","method":"resources/read","params":{"uri":"fixture://inbox"}}`, "", true)
	if err != nil {
		t.Fatal(err)
	}
	reconciledBody, err := io.ReadAll(reconcile.Body)
	reconcile.Body.Close()
	if err != nil || !bytes.Contains(reconciledBody, []byte("fixture content")) {
		t.Fatalf("post-gap reconciliation failed: %s (%v)", reconciledBody, err)
	}
	watchRevocation := reconnectedScan
	if os.Getenv("GPTADMIN_RESOURCE_IDLE_TEST") == "1" {
		reconnected.Body.Close()
		idle, err := request(`{"jsonrpc":"2.0","id":"idle","method":"subscriptions/listen","params":{"notifications":{"resourceSubscriptions":["fixture://idle"]}}}`, "", true)
		if err != nil {
			t.Fatal(err)
		}
		defer idle.Body.Close()
		watchRevocation = bufio.NewScanner(idle.Body)
		if !watchRevocation.Scan() {
			t.Fatal("idle listener did not acknowledge")
		}
		readCounts := func() map[string]any {
			res, err := client.Get(childURL + "/fixture-stats")
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			var values map[string]any
			if err := json.NewDecoder(res.Body).Decode(&values); err != nil {
				t.Fatal(err)
			}
			return values
		}
		before := readCounts()
		<-time.After(60 * time.Second)
		after := readCounts()
		if before["reads"] != after["reads"] || before["toolCalls"] != after["toolCalls"] {
			t.Fatalf("idle stream caused child read or tool call: before=%v after=%v", before, after)
		}
	}
	updatedProfile := filepath.Join(hubDir, "updated-profile.json")
	if err := os.WriteFile(updatedProfile, []byte(`{"profiles":{"fixture-owner":{"id":"fixture-owner","name":"Fixture owner","access_mode":"full","approval_mode":"unrestricted","allowed_targets":["*"],"allowed_tools":["*"],"version":2}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(updatedProfile, filepath.Join(hubDir, "access_profiles_state.json")); err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	go func() {
		for watchRevocation.Scan() {
		}
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("profile revision did not close the live resource stream")
	}
	metricResponse, err = client.Get(base + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	var afterMetrics struct {
		ResourceSubscriptions map[string]float64 `json:"resource_subscriptions"`
	}
	if err := json.NewDecoder(metricResponse.Body).Decode(&afterMetrics); err != nil {
		t.Fatal(err)
	}
	metricResponse.Body.Close()
	if afterMetrics.ResourceSubscriptions["auth_closed_total"] <= metrics.ResourceSubscriptions["auth_closed_total"] {
		t.Fatal("profile revocation did not update aggregate authorization termination count")
	}
}
