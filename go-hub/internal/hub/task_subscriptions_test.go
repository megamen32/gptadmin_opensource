package hub

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMCPTaskSubscriptionStreamsCompletion(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: 1, PollMaxTimeout: 1})
	s.mu.Lock()
	s.shellJobs["stream-task"] = &shellJob{ID: "stream-task", Server: "fixture", CreatedAt: nowFloat(), Status: "running"}
	s.mu.Unlock()
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	payload := `{"jsonrpc":"2.0","id":"listen-1","method":"subscriptions/listen","params":{"notifications":{"taskIds":["stream-task"]},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"extensions":{"io.modelcontextprotocol/tasks":{}}}}}}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/mcp", bytes.NewBufferString(payload))
	req.Header.Set("Authorization", "Bearer ctl")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "subscriptions/listen")
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("not an event stream: %s", response.Header.Get("Content-Type"))
	}
	scanner := bufio.NewScanner(response.Body)
	read := func() map[string]any {
		t.Helper()
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "data: ") {
				var result map[string]any
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &result); err != nil {
					t.Fatal(err)
				}
				return result
			}
		}
		t.Fatalf("stream ended: %v", scanner.Err())
		return nil
	}
	ack := read()
	if ack["method"] != "notifications/subscriptions/acknowledged" || mapValue(mapValue(ack["params"])["_meta"])["io.modelcontextprotocol/subscriptionId"] != "listen-1" {
		t.Fatalf("bad acknowledgement: %v", ack)
	}
	s.mu.Lock()
	s.shellJobs["stream-task"].Status = "completed"
	s.shellJobs["stream-task"].DoneAt = nowFloat()
	s.shellJobs["stream-task"].Result = map[string]any{"stdout": "stream-result"}
	s.mu.Unlock()
	for {
		event := read()
		params := mapValue(event["params"])
		if event["method"] == "notifications/tasks" && params["status"] == "completed" {
			if !strings.Contains(string(mustJSON(t, params)), "stream-result") {
				t.Fatalf("missing result: %v", params)
			}
			break
		}
	}
}

func TestMCPSubscriptionAcknowledgesUnsupportedFiltersWithoutTasksCapability(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: 1, PollMaxTimeout: 1})
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	payload := `{"jsonrpc":"2.0","id":"listen-empty","method":"subscriptions/listen","params":{"notifications":{"promptsListChanged":true},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/mcp", bytes.NewBufferString(payload))
	req.Header.Set("Authorization", "Bearer ctl")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "subscriptions/listen")
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("not an event stream: %s", response.Header.Get("Content-Type"))
	}
	scanner := bufio.NewScanner(response.Body)
	if !scanner.Scan() || !strings.HasPrefix(scanner.Text(), "data: ") {
		t.Fatal("missing acknowledgement")
	}
	var ack map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), &ack); err != nil {
		t.Fatal(err)
	}
	params := mapValue(ack["params"])
	if ack["method"] != "notifications/subscriptions/acknowledged" || len(mapValue(params["notifications"])) != 0 {
		t.Fatalf("unsupported filters must be omitted: %v", ack)
	}
}

func TestMCPTaskSubscriptionRejectsForeignReceipt(t *testing.T) {
	profile := AccessProfile{ID: "limited", Version: 7, AccessMode: accessModeFull}
	s := &Server{accessProfiles: map[string]AccessProfile{"limited": profile}, shellJobs: map[string]*shellJob{
		"private-task": {ID: "private-task", Server: "fixture", Status: "completed", Caller: &taskCaller{ClientID: "owner", TokenID: "owner-token", Subject: "owner", ProfileID: "limited", ProfileVersion: 7}, Result: map[string]any{"sentinel": "private-result"}},
	}, relayJobs: map[string]*relayJob{}}
	req := requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil), map[string]any{"client_id": "foreign", "jti": "foreign-token", "sub": "foreign"})
	req = requestWithAccessProfile(req, profile)
	body := map[string]any{"id": "listen", "params": map[string]any{"notifications": map[string]any{"taskIds": []any{"private-task"}}, "_meta": map[string]any{"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}}}}}
	rec := httptest.NewRecorder()
	s.serveTaskSubscription(rec, req, body, "")
	if strings.Contains(rec.Body.String(), "private-result") || strings.Contains(rec.Body.String(), "notifications/subscriptions/acknowledged") || !strings.Contains(rec.Body.String(), "unknown taskId") {
		t.Fatalf("foreign receipt leaked or was acknowledged: %s", rec.Body.String())
	}
}

func TestMCPSubscriptionRootCatalogChanges(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "mount-owner", DefaultTimeout: 50 * time.Millisecond})
	t.Cleanup(func() { _ = s.Close() })
	handler := s.Handler()
	selection := []string{"mcp:shell:fixture:fixture/browser_open"}
	profile := AccessProfile{AccessMode: accessModeFull, AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}, RootTools: &selection}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, requestWithAccessProfile(r, profile))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	const version = "io.modelcontextprotocol/protocolVersion"
	const subscription = "io.modelcontextprotocol/subscriptionId"
	discovery := rootRPC(t, s, "server/discover", map[string]any{"_meta": map[string]any{version: mcpProtocolVersion}})
	caps := mapValue(mapValue(discovery["result"])["capabilities"])
	if mapValue(caps["tools"])["listChanged"] != true || mapValue(caps["resources"])["listChanged"] != true || mapValue(caps["resources"])["subscribe"] != true {
		t.Errorf("missing root capabilities: %v", discovery)
	}
	payload := `{"jsonrpc":"2.0","id":42,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true,"resourcesListChanged":true,"resourceSubscriptions":["gptadmin://servers","gptadmin://no-such-resource"]},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/mcp", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer mount-owner")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
	r.Header.Set("Mcp-Method", "subscriptions/listen")
	response, err := server.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	read := bufio.NewScanner(response.Body)
	next := func() (string, map[string]any) {
		t.Helper()
		for read.Scan() {
			line, ok := strings.CutPrefix(read.Text(), "data: ")
			if !ok {
				continue
			}
			var msg map[string]any
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				t.Fatal(err)
			}
			params := mapValue(msg["params"])
			if mapValue(params["_meta"])[subscription] != float64(42) {
				t.Fatalf("stream lost the request ID: %v", msg)
			}
			return firstString(msg, "method"), params
		}
		t.Fatalf("stream ended: %v", read.Err())
		return "", nil
	}
	method, params := next()
	filter := mapValue(params["notifications"])
	if method != "notifications/subscriptions/acknowledged" || filter["toolsListChanged"] != true || filter["resourcesListChanged"] != true || string(mustJSON(t, filter["resourceSubscriptions"])) != `["gptadmin://servers"]` {
		t.Fatalf("unexpected acknowledged filter: %s %v", method, params)
	}
	parent := Agent{AgentID: "shell:fixture", Kind: "virtual_shell", Status: "online", Meta: map[string]any{"approved": true}}
	s.mu.Lock()
	s.agents[parent.AgentID] = &parent
	s.localExecutors = map[string]map[string]string{parent.AgentID: {"server_id": "fixture"}}
	s.nodeRuntime = appMountReader{}
	s.mu.Unlock()
	s.UpdateLocalChildCatalog("fixture", []map[string]any{{"ref": "fixture", "enabled": true, "transport": "stdio"}})
	seen := map[string]bool{}
	for len(seen) < 3 {
		method, params = next()
		switch method {
		case "notifications/tools/list_changed", "notifications/resources/list_changed":
		case "notifications/resources/updated":
			if params["uri"] != "gptadmin://servers" {
				t.Fatalf("unexpected URI: %v", params)
			}
		default:
			t.Fatalf("unrequested event: %s", method)
		}
		seen[method] = true
	}
}

func TestPinnedMCPTaskRejectsForeignReadAndCancel(t *testing.T) {
	profile := AccessProfile{ID: "limited", Version: 7, AccessMode: accessModeFull}
	s := &Server{accessProfiles: map[string]AccessProfile{"limited": profile}, shellJobs: map[string]*shellJob{
		"private-task": {ID: "private-task", Server: "fixture", Status: "running", Caller: &taskCaller{ClientID: "owner", TokenID: "owner-token", Subject: "owner", ProfileID: "limited", ProfileVersion: 7}},
	}, relayJobs: map[string]*relayJob{}}
	req := requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/server/fixture/mcp", nil), map[string]any{"client_id": "foreign", "jti": "foreign-token", "sub": "foreign"})
	req = requestWithAccessProfile(req, profile)
	params := map[string]any{"taskId": "private-task", "_meta": map[string]any{"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}}}}
	agent := Agent{AgentID: "shell:fixture", Kind: "shell"}
	for _, method := range []string{"tasks/get", "tasks/cancel"} {
		result, rpcErr, _ := s.agentMCPJSONRPC(req, agent, map[string]any{"method": method, "params": params})
		if rpcErr == nil || result != nil {
			t.Fatalf("foreign %s accepted: result=%v err=%v", method, result, rpcErr)
		}
	}
	if s.shellJobs["private-task"].Status != "running" {
		t.Fatal("foreign cancellation changed task")
	}
}

func TestChildTaskOwnerMatchesExactChild(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: 1, PollMaxTimeout: 1})
	s.mu.Lock()
	s.shellJobs["child-task"] = &shellJob{ID: "child-task", Server: "fixture", ToolName: "mcp_call", Arguments: map[string]any{"ref": "GrepMesh"}, Status: "queued", CreatedAt: nowFloat()}
	s.mu.Unlock()
	if _, err := s.mcpTaskGet("child-task", "mcp:shell:fixture:GrepMesh"); err != nil {
		t.Fatalf("own child task inaccessible: %v", err)
	}
	if _, err := s.mcpTaskGet("child-task", "mcp:shell:fixture:Other"); err == nil {
		t.Fatal("different child could inspect task")
	}
	if _, err := s.mcpTaskCancel("child-task", "mcp:shell:fixture:Other"); err == nil {
		t.Fatal("different child could cancel task")
	}
	if _, err := s.mcpTaskCancel("child-task", "mcp:shell:fixture:GrepMesh"); err != nil {
		t.Fatalf("own child cannot cancel task: %v", err)
	}
}
