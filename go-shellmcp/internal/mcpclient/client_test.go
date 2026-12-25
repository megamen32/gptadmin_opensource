package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestHTTPListAndCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "server/discover":
			http.Error(w, "unknown method", http.StatusBadRequest)
		case "initialize":
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []any{map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object"}}}}})
		case "tools/call":
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}})
		default:
			t.Fatalf("unexpected method %s", req.Method)
		}
	}))
	defer srv.Close()
	agent := supervisor.Agent{Ref: "remote", Transport: "streamable-http", URL: srv.URL, Enabled: true}
	c := New()
	tools, err := c.ListTools(context.Background(), agent)
	if err != nil || len(tools) != 1 || tools[0]["name"] != "echo" {
		t.Fatalf("tools=%#v err=%v", tools, err)
	}
	result, err := c.CallTool(context.Background(), agent, "echo", map[string]any{"value": "x"})
	if err != nil || result["content"] == nil {
		t.Fatalf("result=%#v err=%v", result, err)
	}
}

func TestModernStreamableHTTPUsesRequestMetadataAndHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if got := r.Header.Get("MCP-Protocol-Version"); got != modernProtocolVersion {
			t.Errorf("protocol header=%q", got)
		}
		if got := r.Header.Get("Mcp-Method"); got != req.Method {
			t.Errorf("method header=%q want %q", got, req.Method)
		}
		wantName := ""
		if req.Method == "tools/call" {
			wantName, _ = req.Params.(map[string]any)["name"].(string)
		} else if req.Method == "tasks/get" {
			wantName = "=?base64?INC/0YDQuNCy0LXRgiA=?="
		}
		if got := r.Header.Get("Mcp-Name"); got != wantName {
			t.Errorf("name header=%q want %q", got, wantName)
		}
		params, _ := req.Params.(map[string]any)
		meta, _ := params["_meta"].(map[string]any)
		if meta["io.modelcontextprotocol/protocolVersion"] != modernProtocolVersion {
			t.Errorf("metadata protocol=%v", meta["io.modelcontextprotocol/protocolVersion"])
		}
		if _, ok := meta["io.modelcontextprotocol/clientCapabilities"]; !ok {
			t.Errorf("metadata lacks client capabilities: %#v", meta)
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tasks/get":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"status": "working"}})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []any{map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object"}}}}})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "modern-ok"}}}})
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer srv.Close()

	agent := supervisor.Agent{Ref: "modern-remote", Transport: "streamable-http", URL: srv.URL, ProtocolVersion: modernProtocolVersion, Enabled: true}
	c := New()
	defer c.CloseAll()
	if got, err := c.Request(context.Background(), agent, "tasks/get", map[string]any{"taskId": " привет "}); err != nil || got["status"] != "working" {
		t.Fatalf("task=%v err=%v", got, err)
	}
	tools, err := c.ListTools(context.Background(), agent)
	if err != nil || len(tools) != 1 {
		t.Fatalf("tools=%#v err=%v", tools, err)
	}
	result, err := c.CallTool(context.Background(), agent, "echo", nil)
	if err != nil || !strings.Contains(fmt.Sprint(result["content"]), "modern-ok") {
		t.Fatalf("result=%#v err=%v", result, err)
	}
}

func TestModernHTTPRoutingHeaders(t *testing.T) {
	cases := []struct {
		method string
		params map[string]any
		want   string
	}{
		{"tools/list", nil, ""},
		{"tools/call", map[string]any{"name": "echo"}, "echo"},
		{"prompts/get", map[string]any{"name": "привет"}, "=?base64?0L/RgNC40LLQtdGC?="},
		{"resources/read", map[string]any{"uri": "file:///a"}, "file:///a"},
		{"tools/call", map[string]any{"name": "=?base64?abc?="}, "=?base64?PT9iYXNlNjQ/YWJjPz0=?="},
		{"prompts/get", map[string]any{"name": " x "}, "=?base64?IHgg?="},
		{"tools/call", map[string]any{"name": "a\nb"}, "=?base64?YQpi?="},
		{"tasks/get", map[string]any{"taskId": "task-1"}, "task-1"},
		{"tasks/update", map[string]any{"taskId": " привет "}, "=?base64?INC/0YDQuNCy0LXRgiA=?="},
		{"tasks/cancel", map[string]any{"taskId": "=?base64?abc?="}, "=?base64?PT9iYXNlNjQ/YWJjPz0=?="},
		{"tasks/result", map[string]any{"taskId": "task-1"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.method+tc.want, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			setModernRemoteHeaders(req, tc.method, tc.params, supervisor.Agent{ProtocolVersion: modernProtocolVersion})
			if got := req.Header.Get("Mcp-Name"); got != tc.want {
				t.Errorf("Mcp-Name=%q, want %q", got, tc.want)
			}
		})
	}
}

func TestLegacyTaskRoutingHeadersUnchanged(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	setModernRemoteHeaders(req, "tasks/get", map[string]any{"taskId": "task-1"}, supervisor.Agent{ProtocolVersion: protocolVersion})
	if req.Header.Get("Mcp-Method") != "" || req.Header.Get("Mcp-Name") != "" {
		t.Fatalf("legacy request has modern routing headers: %v", req.Header)
	}
}

func TestStreamableHTTPReadsUntilMatchingResponseID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		switch req.Method {
		case "server/discover":
			http.Error(w, "unknown method", http.StatusBadRequest)
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
			_, _ = fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{\"tools\":[{\"name\":\"after-progress\",\"inputSchema\":{\"type\":\"object\"}}]}}\n\n", req.ID)
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer srv.Close()

	tools, err := New().ListTools(context.Background(), supervisor.Agent{Ref: "events", Transport: "streamable-http", URL: srv.URL, Enabled: true})
	if err != nil || len(tools) != 1 || tools[0]["name"] != "after-progress" {
		t.Fatalf("tools=%#v err=%v", tools, err)
	}
}

func TestStreamableHTTPSessionIsReusedAndDeletedOnClose(t *testing.T) {
	var initializes atomic.Int32
	var deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if r.Header.Get("Mcp-Session-Id") != "strict-session" {
				t.Errorf("DELETE session=%q", r.Header.Get("Mcp-Session-Id"))
			}
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "server/discover":
			http.Error(w, "unknown method", http.StatusBadRequest)
		case "initialize":
			initializes.Add(1)
			w.Header().Set("Mcp-Session-Id", "strict-session")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}}})
		case "notifications/initialized":
			if r.Header.Get("Mcp-Session-Id") != "strict-session" {
				t.Errorf("initialized session=%q", r.Header.Get("Mcp-Session-Id"))
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != "strict-session" {
				t.Errorf("tools/list session=%q", r.Header.Get("Mcp-Session-Id"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []any{map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object"}}},
				},
			})
		case "tools/call":
			if r.Header.Get("Mcp-Session-Id") != "strict-session" {
				t.Errorf("tools/call session=%q", r.Header.Get("Mcp-Session-Id"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "ok"}},
				},
			})
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer srv.Close()

	c := New()
	agent := supervisor.Agent{Ref: "strict", Transport: "streamable-http", URL: srv.URL, Enabled: true}
	if _, err := c.ListTools(context.Background(), agent); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CallTool(context.Background(), agent, "echo", nil); err != nil {
		t.Fatal(err)
	}
	c.CloseAll()
	if got := initializes.Load(); got != 1 {
		t.Fatalf("initialize requests=%d want one reused session", got)
	}
	if got := deletes.Load(); got != 1 {
		t.Fatalf("DELETE requests=%d want one", got)
	}
}

func TestStreamableHTTPCloseAcceptsUnsupportedDelete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "optional-delete")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []any{}}})
		}
	}))
	defer srv.Close()
	c := New()
	agent := supervisor.Agent{Ref: "optional-delete", Transport: "streamable-http", URL: srv.URL, Enabled: true}
	if _, err := c.ListTools(context.Background(), agent); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(agent.Ref); err != nil {
		t.Fatalf("Close rejected server without DELETE support: %v", err)
	}
}

func TestStreamableHTTPUsesNegotiatedProtocolVersion(t *testing.T) {
	const negotiated = "2024-11-05"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Method != "initialize" && r.Header.Get("MCP-Protocol-Version") != negotiated {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "expected negotiated protocol %s", negotiated)
			return
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "versioned")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": negotiated, "capabilities": map[string]any{}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []any{map[string]any{"name": "versioned", "inputSchema": map[string]any{"type": "object"}}},
				},
			})
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer srv.Close()

	tools, err := New().ListTools(context.Background(), supervisor.Agent{Ref: "versioned", Transport: "streamable-http", URL: srv.URL, Enabled: true})
	if err != nil || len(tools) != 1 || tools[0]["name"] != "versioned" {
		t.Fatalf("tools=%#v err=%v", tools, err)
	}
}

func TestStreamableHTTPReinitializesAfterSessionNotFound(t *testing.T) {
	var initializes atomic.Int32
	var rejected atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "server/discover":
			http.Error(w, "unknown method", http.StatusBadRequest)
		case "initialize":
			if sessionID := r.Header.Get("Mcp-Session-Id"); sessionID != "" {
				t.Errorf("initialize retained expired session %q", sessionID)
				http.Error(w, "expired session", http.StatusNotFound)
				return
			}
			count := initializes.Add(1)
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("session-%d", count))
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if !rejected.Swap(true) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []any{map[string]any{"name": "recovered", "inputSchema": map[string]any{"type": "object"}}}}})
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer srv.Close()
	tools, err := New().ListTools(context.Background(), supervisor.Agent{Ref: "recover", Transport: "streamable-http", URL: srv.URL, Enabled: true})
	if err != nil || len(tools) != 1 || tools[0]["name"] != "recovered" {
		t.Fatalf("tools=%#v err=%v", tools, err)
	}
	if got := initializes.Load(); got != 2 {
		t.Fatalf("initialize requests=%d want 2 after 404 recovery", got)
	}
}

func TestLegacySSEListAndCallUsesEndpointStream(t *testing.T) {
	events := make(chan []byte, 8)
	var streamCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sse":
			streamCount.Add(1)
			if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
				t.Errorf("GET Accept=%q", r.Header.Get("Accept"))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: endpoint\ndata: /message?sessionId=test-session\n\n")
			w.(http.Flusher).Flush()
			for {
				select {
				case payload := <-events:
					_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/message":
			if r.URL.Query().Get("sessionId") != "test-session" {
				t.Errorf("POST sessionId=%q", r.URL.Query().Get("sessionId"))
			}
			var req rpcRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode POST: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			var result map[string]any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}}
			case "notifications/initialized":
				return
			case "tools/list":
				result = map[string]any{"tools": []any{map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object"}}}}
			case "tools/call":
				result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "legacy-sse-ok"}}}
			default:
				t.Errorf("unexpected method %q", req.Method)
				return
			}
			payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			if err != nil {
				t.Errorf("encode response: %v", err)
				return
			}
			events <- payload
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	agent := supervisor.Agent{Ref: "legacy", Transport: "sse", URL: srv.URL + "/sse", Enabled: true}
	c := New()
	defer c.CloseAll()
	tools, err := c.ListTools(context.Background(), agent)
	if err != nil || len(tools) != 1 || tools[0]["name"] != "echo" {
		t.Fatalf("tools=%#v err=%v", tools, err)
	}
	result, err := c.CallTool(context.Background(), agent, "echo", map[string]any{"value": "x"})
	if err != nil || !strings.Contains(fmt.Sprint(result["content"]), "legacy-sse-ok") {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	if got := streamCount.Load(); got != 1 {
		t.Fatalf("legacy SSE streams=%d want one reused session", got)
	}
}

func TestLegacySSEOpenHonorsContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := New()
	agent := supervisor.Agent{Ref: "hung-sse", Transport: "sse", URL: srv.URL, Enabled: true}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.ListTools(ctx, agent)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ListTools error=%v want deadline exceeded", err)
		}
	case <-time.After(200 * time.Millisecond):
		_ = c.Close(agent.Ref)
		t.Fatal("legacy SSE endpoint discovery ignored context cancellation")
	}
}

func TestStdioListAndCall(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "child.sh")
	body := `#!/bin/sh
while IFS= read -r line; do
 case "$line" in
  *'"method":"initialize"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}' ;;
  *'"method":"notifications/initialized"'*) ;;
  *'"method":"tools/list"'*) printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"echo","inputSchema":{"type":"object"}}]}}' ;;
  *'"method":"tools/call"'*) printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"stdio-ok"}]}}' ;;
 esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	agent := supervisor.Agent{Ref: "local", Transport: "stdio", Command: script, Enabled: true}
	c := New()
	defer c.CloseAll()
	tools, err := c.ListTools(context.Background(), agent)
	if err != nil || len(tools) != 1 || fmt.Sprint(tools[0]["name"]) != "echo" {
		t.Fatalf("tools=%#v err=%v", tools, err)
	}
	result, err := c.CallTool(context.Background(), agent, "echo", nil)
	if err != nil || result["content"] == nil {
		t.Fatalf("result=%#v err=%v", result, err)
	}
}

func TestModernStdioListAndCallUsesDiscoveryMetadata(t *testing.T) {
	dir := t.TempDir()
	requests := filepath.Join(dir, "requests")
	script := filepath.Join(dir, "modern-child.sh")
	body := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$REQUESTS_FILE"
  case "$line" in
    *'"method":"initialize"'*) exit 97 ;;
    *'"method":"server/discover"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"supportedVersions":["2026-07-28"],"capabilities":{"tools":{"listChanged":false}}}}' ;;
    *'"method":"tools/list"'*) printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"echo","inputSchema":{"type":"object"}}]}}' ;;
    *'"method":"tools/call"'*) printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"modern-stdio-ok"}]}}' ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	agent := supervisor.Agent{
		Ref:             "modern-local",
		Transport:       "stdio",
		Command:         script,
		Env:             map[string]string{"REQUESTS_FILE": requests},
		ProtocolVersion: "2026-07-28",
		Enabled:         true,
	}
	c := New()
	defer c.CloseAll()
	tools, err := c.ListTools(context.Background(), agent)
	if err != nil || len(tools) != 1 || fmt.Sprint(tools[0]["name"]) != "echo" {
		t.Fatalf("tools=%#v err=%v", tools, err)
	}
	result, err := c.CallTool(context.Background(), agent, "echo", nil)
	if err != nil || !strings.Contains(fmt.Sprint(result["content"]), "modern-stdio-ok") {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	data, err := os.ReadFile(requests)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 {
		t.Fatalf("requests=%q", lines)
	}
	for _, line := range lines {
		if !strings.Contains(line, "io.modelcontextprotocol/protocolVersion") ||
			!strings.Contains(line, "io.modelcontextprotocol/clientCapabilities") {
			t.Fatalf("modern request lacks required metadata: %s", line)
		}
	}
}

func TestRealShellMCPChildModernAndLegacy(t *testing.T) {
	bin := os.Getenv("MCPCLIENT_REAL_CHILD")
	if bin == "" {
		t.Skip("set MCPCLIENT_REAL_CHILD to a built shellmcp-go executable")
	}
	dir := t.TempDir()
	for _, key := range []string{"SHELL_SPOOL_DIR", "SHELLMCP_SPOOL_DIR", "SHELL_SPILL_DIR", "SHELLMCP_SPILL_DIR", "SHELL_IDENTITY_DIR", "SHELLMCP_IDENTITY_DIR", "SHELL_OUTBOX_DIR", "SHELLMCP_OUTBOX_DIR", "SHELL_DEFAULT_HOME", "SHELL_DEFAULT_CWD", "HOME"} {
		t.Setenv(key, dir)
	}
	t.Setenv("SHELLMCP_MCP_CONFIG", filepath.Join(dir, "agents.json"))
	t.Setenv("SHELLMCP_AUDIT_LOG", filepath.Join(dir, "audit.log"))
	for _, key := range []string{"SHELLMCP_QUEUE", "SHELL_QUEUE", "SHELL_HEARTBEAT", "SHELLMCP_HEARTBEAT"} {
		t.Setenv(key, "0")
	}
	for _, version := range []string{"", modernProtocolVersion} {
		t.Run("version="+version, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			client := New()
			defer client.CloseAll()
			agent := supervisor.Agent{Ref: "real-child", Transport: "stdio", Command: bin, Args: []string{"--mcp-stdio"}, ProtocolVersion: version, Enabled: true}
			tools, err := client.ListTools(ctx, agent)
			if err != nil || len(tools) == 0 {
				cancel()
				t.Fatalf("list tools: count=%d err=%v", len(tools), err)
			}
			cancel()
			result, err := client.CallTool(context.Background(), agent, "system_info", nil)
			if err != nil || result["content"] == nil || result["isError"] == true {
				t.Fatalf("system_info: result=%v err=%v", result, err)
			}
		})
	}
}

func TestRealShellMCPHTTPChildModernAndLegacy(t *testing.T) {
	bin := os.Getenv("MCPCLIENT_REAL_CHILD")
	if bin == "" {
		t.Skip("set MCPCLIENT_REAL_CHILD to a built shellmcp-go executable")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	listener.Close()
	dir := t.TempDir()
	cmd := exec.Command(bin)
	cmd.Env = []string{"HOME=" + dir, "PATH=/usr/bin:/bin", "SHELL_HOST=127.0.0.1", "SHELL_PORT=" + port,
		"SHELL_TOKEN=test-only", "SHELLMCP_QUEUE=0", "SHELL_HEARTBEAT=0", "SHELL_SPOOL_DIR=" + dir,
		"SHELL_IDENTITY_DIR=" + dir, "SHELLMCP_MCP_CONFIG=" + filepath.Join(dir, "agents.json")}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	url := "http://" + addr + "/mcp"
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child listener unavailable: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, version := range []string{"", modernProtocolVersion} {
		t.Run("version="+version, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			client := New()
			defer client.CloseAll()
			agent := supervisor.Agent{Ref: "real-http-child", Transport: "streamable-http", URL: url, ProtocolVersion: version, Headers: map[string]string{"Authorization": "Bearer test-only"}, Enabled: true}
			result, err := client.Request(ctx, agent, "resources/read", map[string]any{"uri": "shellmcp://system/health"})
			if err != nil || result["contents"] == nil {
				t.Fatalf("resources/read: result=%v err=%v", result, err)
			}
		})
	}
}

func TestDisabledAgentRejected(t *testing.T) {
	_, err := New().ListTools(context.Background(), supervisor.Agent{Ref: "off", Transport: "streamable-http", URL: "http://127.0.0.1", Enabled: false})
	if err == nil {
		t.Fatal("expected disabled error")
	}
}

func TestStdioCompletedOperationSurvivesCancellation(t *testing.T) {
	for i := 0; i < 100; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		terminated := make(chan struct{})
		finish := watchStdioCancellation(ctx, func() { close(terminated) })
		finish()
		cancel()
		select {
		case <-terminated:
			t.Fatal("cancel killed a completed session")
		default:
		}
	}
}

func TestStdioCancellationFinishesBeforeReuse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	finish := watchStdioCancellation(ctx, func() { close(started); <-release })
	cancel()
	<-started
	go func() { finish(); close(finished) }()
	select {
	case <-finished:
		t.Fatal("returned while termination was still running")
	default:
	}
	close(release)
	<-finished
}

func TestStdioSessionIsReusedAcrossListAndCall(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "starts")
	script := filepath.Join(dir, "child.sh")
	body := `#!/bin/sh
echo x >> "$COUNT_FILE"
while IFS= read -r line; do
 case "$line" in
  *'"method":"initialize"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}' ;;
  *'"method":"notifications/initialized"'*) ;;
  *'"method":"tools/list"'*) printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"echo","inputSchema":{"type":"object"}}]}}' ;;
  *'"method":"tools/call"'*) printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"ok"}]}}' ;;
 esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	agent := supervisor.Agent{Ref: "reused", Transport: "stdio", Command: script, Env: map[string]string{"COUNT_FILE": counter}, Enabled: true}
	c := New()
	defer c.CloseAll()
	ctx, cancel := context.WithCancel(context.Background())
	_, err := c.ListTools(ctx, agent)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CallTool(context.Background(), agent, "echo", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "x"); got != 1 {
		t.Fatalf("process starts=%d data=%q", got, data)
	}
	if err := c.Close(agent.Ref); err != nil {
		t.Fatal(err)
	}
}

func TestStdioChildStderrCaptureIsBounded(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "noisy-child.sh")
	body := `#!/bin/sh
dd if=/dev/zero bs=1024 count=1024 2>/dev/null | tr '\000' x >&2
while IFS= read -r line; do
 case "$line" in
  *'"method":"initialize"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}' ;;
  *'"method":"notifications/initialized"'*) ;;
  *'"method":"tools/list"'*) printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"quiet-tool","inputSchema":{"type":"object"}}]}}' ;;
 esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	c := New()
	defer c.CloseAll()
	agent := supervisor.Agent{Ref: "noisy", Transport: "stdio", Command: script, Enabled: true}
	if _, err := c.ListTools(context.Background(), agent); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	session := c.stdio[agent.Ref]
	c.mu.Unlock()
	if session == nil {
		t.Fatal("stdio session was not retained")
	}
	session.mu.Lock()
	captured := session.stderr.Len()
	session.mu.Unlock()
	if captured > 64<<10 {
		t.Fatalf("captured child stderr=%d bytes want <=65536", captured)
	}
}

func TestCloseCancelsStartingStdioSession(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	script := filepath.Join(dir, "hung-child.sh")
	body := `#!/bin/sh
echo started > "$STARTED_FILE"
while IFS= read -r line; do
  : # Deliberately never answer initialize.
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	c := New()
	agent := supervisor.Agent{Ref: "hung", Transport: "stdio", Command: script, Env: map[string]string{"STARTED_FILE": started}, Enabled: true}
	startDone := make(chan error, 1)
	go func() { startDone <- c.Start(context.Background(), agent) }()
	waitForFile(t, started)

	closeDone := make(chan error, 1)
	go func() { closeDone <- c.Close(agent.Ref) }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Close blocked behind a child stuck in initialize")
	}
	select {
	case <-startDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("starting request did not stop after Close")
	}
}

func TestStdioCallCancellationClosesBlockedSession(t *testing.T) {
	for _, blockedMethod := range []string{"initialize", "tools/list"} {
		t.Run(blockedMethod, func(t *testing.T) {
			dir := t.TempDir()
			started := filepath.Join(dir, "request-received")
			script := filepath.Join(dir, "blocked-call.sh")
			body := `#!/bin/sh
while IFS= read -r line; do
 case "$line" in
  *'"method":"initialize"'*)
    if [ "$BLOCK_METHOD" = "initialize" ]; then
      touch "$STARTED_FILE"
    else
      printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}'
    fi ;;
  *'"method":"notifications/initialized"'*) ;;
  *'"method":"tools/list"'*) touch "$STARTED_FILE" ;; # Never answer the call.
 esac
done
`
			if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			c := New()
			defer c.CloseAll()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := c.ListTools(ctx, supervisor.Agent{
					Ref: "blocked", Transport: "stdio", ProtocolVersion: "legacy", Command: script, Enabled: true,
					Env: map[string]string{"BLOCK_METHOD": blockedMethod, "STARTED_FILE": started},
				})
				done <- err
			}()
			// Cancel only after the actual child has received the selected request.
			// Slow startup must not silently change which lifecycle phase is tested.
			waitForFile(t, started)
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("ListTools error=%v want context canceled", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("canceled request did not release its child")
			}
			if status := c.Status("blocked"); status.Running {
				t.Fatalf("blocked session still running after cancellation: %+v", status)
			}
		})
	}
}

func TestQueuedStdioCallUsesFreshPipeAfterInFlightCancellation(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "child.sh")
	started := filepath.Join(dir, "reconnect-started")
	body := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"capabilities":{}}}' ;;
    *'"name":"reconnect"'*) touch "$1" ;;
    *'"name":"inventory"'*) printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"tabs":[]}}' ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	agent := supervisor.Agent{ProtocolVersion: "legacy", Ref: "browser", Transport: "stdio", Command: script, Args: []string{started}, Enabled: true}
	c := New()
	defer c.CloseAll()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := c.CallTool(ctx, agent, "reconnect", nil)
		first <- err
	}()
	waitForFile(t, started)
	second := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		result, err := c.CallTool(ctx, agent, "inventory", nil)
		if err == nil && result["tabs"] == nil {
			err = fmt.Errorf("missing inventory: %v", result)
		}
		second <- err
	}()
	// Give the second caller time to queue behind the unanswered reconnect.
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("reconnect error = %v, want cancellation", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("queued inventory: %v", err)
	}
}

func TestQueuedStdioCallDoesNotReviveClosedGeneration(t *testing.T) {
	for name, closeChild := range map[string]func(*Client, string) error{
		"Close":    func(c *Client, ref string) error { return c.Close(ref) },
		"CloseAll": func(c *Client, _ string) error { c.CloseAll(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "child.sh")
			started := filepath.Join(dir, "reconnect-started")
			starts := filepath.Join(dir, "starts")
			body := `#!/bin/sh
echo x >> "$2"
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"capabilities":{}}}' ;;
    *'"name":"reconnect"'*) touch "$1" ;;
    *'"name":"inventory"'*) printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"tabs":[]}}' ;;
  esac
done
`
			if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			agent := supervisor.Agent{ProtocolVersion: "legacy", Ref: "browser", Transport: "stdio", Command: script, Args: []string{started, starts}, Enabled: true}
			c := New()
			defer c.CloseAll()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			first := make(chan error, 1)
			go func() {
				_, err := c.CallTool(ctx, agent, "reconnect", nil)
				first <- err
			}()
			waitForFile(t, started)
			second := make(chan error, 1)
			go func() {
				_, err := c.CallTool(ctx, agent, "inventory", nil)
				second <- err
			}()
			// Keep the request queued behind the unanswered call before retiring its generation.
			time.Sleep(50 * time.Millisecond)
			if err := closeChild(c, agent.Ref); err != nil {
				t.Fatal(err)
			}
			if err := <-first; err == nil {
				t.Fatal("in-flight request unexpectedly survived explicit Close")
			}
			if err := <-second; err == nil {
				t.Fatal("queued request restarted the explicitly closed child")
			}
			if status := c.Status(agent.Ref); status.Running {
				t.Fatalf("queued request revived the closed child: %+v", status)
			}
			data, err := os.ReadFile(starts)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(data), "x"); got != 1 {
				t.Fatalf("process starts=%d, want one before explicit Close", got)
			}

		})
	}
}

func TestQueuedStdioCallDoesNotReviveRetiredGenerationAfterCloseAll(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "child.sh")
	starts := filepath.Join(dir, "starts")
	body := `#!/bin/sh
echo x >> "$1"
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"capabilities":{}}}' ;;
    *'"name":"inventory"'*) printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"tabs":[]}}' ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	agent := supervisor.Agent{ProtocolVersion: "legacy", Ref: "browser", Transport: "stdio", Command: script, Args: []string{starts}, Enabled: true}
	c := New()
	defer c.CloseAll()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.Start(ctx, agent); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	session := c.stdio[agent.Ref]
	c.mu.Unlock()
	session.mu.Lock()
	locked := true
	defer func() {
		if locked {
			session.mu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, err := c.CallTool(ctx, agent, "inventory", nil)
		done <- err
	}()
	// Keep dispatch queued until its retired session has left the active map.
	time.Sleep(50 * time.Millisecond)
	c.closeIfCurrent(agent.Ref, session)
	c.CloseAll()
	session.mu.Unlock()
	locked = false
	if err := <-done; err == nil {
		t.Fatal("queued request recreated a retired child after CloseAll")
	}
	data, err := os.ReadFile(starts)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "x"); got != 1 {
		t.Fatalf("process starts=%d, want no restart after CloseAll", got)
	}
}

func TestCloseGenerationRejectsSessionStartingFromStaleSnapshot(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "child.sh")
	body := `#!/bin/sh
while IFS= read -r line; do
 case "$line" in
  *'"method":"initialize"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}' ;;
  *'"method":"notifications/initialized"'*) ;;
 esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	c := New()
	validatorEntered := make(chan struct{})
	releaseValidator := make(chan struct{})
	c.SetAgentValidator(func(supervisor.Agent) bool {
		close(validatorEntered)
		<-releaseValidator
		return true
	})
	agent := supervisor.Agent{Ref: "stale", Transport: "stdio", Command: script, Enabled: true}
	startDone := make(chan error, 1)
	go func() { startDone <- c.Start(context.Background(), agent) }()
	<-validatorEntered
	closeDone := make(chan error, 1)
	go func() { closeDone <- c.Close(agent.Ref) }()
	time.Sleep(10 * time.Millisecond)
	close(releaseValidator)
	if err := <-closeDone; err != nil {
		t.Fatal(err)
	}
	if err := <-startDone; err == nil {
		t.Fatal("stale start unexpectedly published a session")
	}
	if status := c.Status(agent.Ref); status.Running {
		t.Fatalf("stale session remained active: %+v", status)
	}
}

func TestCloseRejectsWaiterFromInvalidatedGeneration(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "starts")
	script := filepath.Join(dir, "generation-child.sh")
	body := `#!/bin/sh
echo x >> "$COUNT_FILE"
instance=$(wc -l < "$COUNT_FILE" | tr -d ' ')
while IFS= read -r line; do
 case "$line" in
  *'"method":"initialize"'*)
    if [ "$instance" -gt 1 ]; then
      printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}'
    fi ;;
  *'"method":"notifications/initialized"'*) ;;
 esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	c := New()
	agent := supervisor.Agent{Ref: "generation", Transport: "stdio", Command: script, Env: map[string]string{"COUNT_FILE": counter}, Enabled: true}
	firstDone := make(chan error, 1)
	secondDone := make(chan error, 1)
	go func() { firstDone <- c.Start(context.Background(), agent) }()
	waitForFile(t, counter)
	go func() { secondDone <- c.Start(context.Background(), agent) }()
	time.Sleep(20 * time.Millisecond)
	if err := c.Close(agent.Ref); err != nil {
		t.Fatal(err)
	}
	if err := <-firstDone; err == nil {
		t.Fatal("first invalidated start unexpectedly succeeded")
	}
	select {
	case err := <-secondDone:
		if err == nil {
			t.Fatal("waiter from invalidated generation restarted the child")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("waiter from invalidated generation did not stop")
	}
	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if starts := strings.Count(string(data), "x"); starts != 1 {
		t.Fatalf("child starts=%d want 1; stale waiter restarted it", starts)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}
