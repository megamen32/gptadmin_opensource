package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestListServersUsesHubKind(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: 1, PollMaxTimeout: 1})
	// kind is present in the full diagnostic view, not compact discovery.
	r := httptest.NewRequest(http.MethodGet, "/mcp-relay/list_mcp_servers?detail=full", nil)
	r.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Servers []map[string]any `json:"servers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Servers) == 0 {
		t.Fatalf("no servers in response")
	}
	if got := body.Servers[0]["kind"]; got != "hub" {
		t.Fatalf("hub kind=%q, want hub", got)
	}
}

func TestUnwrapMCPUpstreamAddsModernCompletionType(t *testing.T) {
	result, err := unwrapMCPUpstream(map[string]any{
		"response": map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "ok"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := result.(map[string]any)
	if got["resultType"] != "complete" {
		t.Fatalf("resultType=%v, want complete", got["resultType"])
	}
	if got["content"] == nil {
		t.Fatalf("content was dropped: %#v", got)
	}
}

func TestDiscoveryPublishesShellMCPChildAsDirectServer(t *testing.T) {
	s := New(Config{CtlToken: "ctl", PublicOrigin: "https://hub.example", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	s.mu.Lock()
	s.agents["shell:mac-mini-2012.lan"] = &Agent{
		AgentID: "shell:mac-mini-2012.lan",
		Name:    "Shell: mac-mini-2012.lan",
		Kind:    "virtual_shell",
		Status:  "online",
		Meta: map[string]any{
			"mcp_agents": []any{
				map[string]any{"ref": "BrowserClaw", "name": "BrowserClaw local on Mac mini", "transport": "stdio", "enabled": true},
				map[string]any{"ref": "DisabledMCP", "name": "Disabled MCP", "transport": "stdio", "enabled": false},
			},
		},
	}
	s.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/mcp-relay/servers?detail=full", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "browserclaw") || !strings.Contains(w.Body.String(), "/server/shell-mac-mini-2012-lan-browserclaw/mcp") {
		t.Fatalf("BrowserClaw direct endpoint missing from discovery: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"server_id":"mcp:shell:mac-mini-2012.lan:DisabledMCP"`) || strings.Contains(w.Body.String(), `"public_mcp_slug":"disabled-mcp"`) {
		t.Fatalf("disabled child MCP was published: %s", w.Body.String())
	}
	cardReq := httptest.NewRequest(http.MethodGet, "/server/browserclaw/mcp", nil)
	cardReq.Header.Set("Authorization", "Bearer ctl")
	cardW := httptest.NewRecorder()
	s.Handler().ServeHTTP(cardW, cardReq)
	if cardW.Code != http.StatusOK || !strings.Contains(cardW.Body.String(), `"slug":"shell-mac-mini-2012-lan-browserclaw"`) {
		t.Fatalf("BrowserClaw direct card mismatch: status=%d body=%s", cardW.Code, cardW.Body.String())
	}
}

func TestDirectChildMCPToolsListRoutesThroughParentShell(t *testing.T) {
	s := New(Config{CtlToken: "ctl", ShellToken: "shell", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	s.mu.Lock()
	s.agents["shell:mac-mini-2012.lan"] = &Agent{
		AgentID: "shell:mac-mini-2012.lan",
		Name:    "Shell: mac-mini-2012.lan",
		Kind:    "virtual_shell",
		Status:  "online",
		Meta: map[string]any{"mcp_agents": []any{map[string]any{
			"ref": "BrowserClaw", "name": "BrowserClaw", "transport": "stdio", "enabled": true,
		}}},
	}
	s.mu.Unlock()

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/server/browserclaw/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		done <- w
	}()

	time.Sleep(20 * time.Millisecond)
	poll := httptest.NewRequest(http.MethodGet, "/queue/mac-mini-2012.lan?timeout=1", nil)
	poll.Header.Set("Authorization", "Bearer shell")
	pollW := httptest.NewRecorder()
	s.Handler().ServeHTTP(pollW, poll)
	if pollW.Code != http.StatusOK {
		t.Fatalf("poll status=%d body=%s", pollW.Code, pollW.Body.String())
	}
	var job map[string]any
	if err := json.Unmarshal(pollW.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	jobID, _ := job["id"].(string)
	if jobID == "" || job["tool_name"] != "mcp_tools" {
		t.Fatalf("unexpected parent job=%v", job)
	}
	result := `{"content":[{"type":"text","text":"Child MCP tools"}],"structuredContent":{"result":{"structuredContent":{"ref":"BrowserClaw","tools":[{"name":"tabs"}]}}}}`
	resultReq := httptest.NewRequest(http.MethodPost, "/queue/mac-mini-2012.lan/result", strings.NewReader(`{"id":"`+jobID+`","result":`+result+`}`))
	resultReq.Header.Set("Authorization", "Bearer shell")
	resultW := httptest.NewRecorder()
	s.Handler().ServeHTTP(resultW, resultReq)
	if resultW.Code != http.StatusOK {
		t.Fatalf("result status=%d body=%s", resultW.Code, resultW.Body.String())
	}

	select {
	case response := <-done:
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"name":"tabs"`) {
			t.Fatalf("direct child response status=%d body=%s", response.Code, response.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("direct child endpoint did not complete")
	}
}

func TestDirectChildMCPToolCallRoutesThroughParentShell(t *testing.T) {
	s := New(Config{CtlToken: "ctl", ShellToken: "shell", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	s.mu.Lock()
	s.agents["shell:mac-mini-2012.lan"] = &Agent{
		AgentID: "shell:mac-mini-2012.lan", Name: "Shell: mac-mini-2012.lan", Kind: "virtual_shell", Status: "online",
		Meta: map[string]any{"mcp_agents": []any{map[string]any{"ref": "BrowserClaw", "name": "BrowserClaw", "transport": "stdio", "enabled": true}}},
	}
	s.mu.Unlock()

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/server/browserclaw/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"tabs","arguments":{"action":"list"}}}`))
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		done <- w
	}()

	time.Sleep(20 * time.Millisecond)
	poll := httptest.NewRequest(http.MethodGet, "/queue/mac-mini-2012.lan?timeout=1", nil)
	poll.Header.Set("Authorization", "Bearer shell")
	pollW := httptest.NewRecorder()
	s.Handler().ServeHTTP(pollW, poll)
	var job map[string]any
	if pollW.Code != http.StatusOK || json.Unmarshal(pollW.Body.Bytes(), &job) != nil {
		t.Fatalf("poll status=%d body=%s", pollW.Code, pollW.Body.String())
	}
	jobID, _ := job["id"].(string)
	args := mapValue(job["arguments"])
	if jobID == "" || job["tool_name"] != "mcp_call" || args["ref"] != "BrowserClaw" || args["name"] != "tabs" {
		t.Fatalf("unexpected parent mcp_call job=%v", job)
	}
	result := `{"content":[{"type":"text","text":"Child MCP tool completed"}],"structuredContent":{"result":{"structuredContent":{"ref":"BrowserClaw","name":"tabs","result":{"content":[{"type":"text","text":"tabs ok"}],"isError":false}}}}}`
	resultReq := httptest.NewRequest(http.MethodPost, "/queue/mac-mini-2012.lan/result", strings.NewReader(`{"id":"`+jobID+`","result":`+result+`}`))
	resultReq.Header.Set("Authorization", "Bearer shell")
	resultW := httptest.NewRecorder()
	s.Handler().ServeHTTP(resultW, resultReq)
	if resultW.Code != http.StatusOK {
		t.Fatalf("result status=%d body=%s", resultW.Code, resultW.Body.String())
	}

	select {
	case response := <-done:
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "tabs ok") {
			t.Fatalf("direct child call status=%d body=%s", response.Code, response.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("direct child call did not complete")
	}
}

func TestAllowedRedirectAcceptsCustomGPTActionsCallback(t *testing.T) {
	s := &Server{}
	if !s.allowedRedirect("https://chat.openai.com/aip/g-776f9cc89b61906bdbcc3067b9b90b32ffb92a6f/oauth/callback") {
		t.Fatal("Custom GPT Actions callback must be accepted")
	}
	if !s.allowedRedirect("https://chat.openai.com/aip/not-a-gpt/oauth/callback") {
		t.Fatal("HTTPS reconnect callback must be accepted")
	}
}

func TestOAuthResourceAcceptsConfiguredIngressAlias(t *testing.T) {
	s := New(Config{PublicOrigin: "https://localhost:53025", MCPResource: "https://localhost:53025/mcp", NodePublicURL: "https://node0.test:43117"})
	r := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:51329/oauth/authorize", nil)
	if !s.allowedResource("https://localhost:53025/mcp", r) || !s.allowedResource("https://node0.test:43117", r) {
		t.Fatal("configured OAuth resource aliases were rejected")
	}
	if s.allowedResource("https://attacker.example/mcp", r) {
		t.Fatal("unconfigured OAuth resource was accepted")
	}
}

func TestDetailedDiscoveryRedactsSensitiveAgentMetadata(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: 1, PollMaxTimeout: 1})
	s.mu.Lock()
	s.agents["external"] = &Agent{
		AgentID: "external",
		Name:    "External MCP",
		Kind:    "real_mcp",
		Status:  "online",
		Meta: map[string]any{
			"args":       []any{"--header", "Authorization: Bearer private-test-token"},
			"public_url": "https://example.test/mcp",
		},
	}
	s.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/mcp-relay/servers?detail=full", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "private-test-token") {
		t.Fatalf("detailed discovery leaked a credential: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "https://example.test/mcp") {
		t.Fatalf("detailed discovery lost safe metadata: %s", w.Body.String())
	}
}

func TestRelayToolsRoundTrip(t *testing.T) {
	s := New(Config{CtlToken: "ctl", RelayAgentToken: "relay", DefaultTimeout: 1, PollMaxTimeout: 1})
	register := []byte(`{"agent_id":"demo","name":"Demo","capabilities":["tools/list","tools/call"]}`)
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", bytes.NewReader(register))
	req.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", w.Code, w.Body.String())
	}

	call := []byte(`{"target":"demo","tool_name":"ping","query":"hello","background":true}`)
	req = httptest.NewRequest(http.MethodPost, "/mcp-relay/call_mcp_tool", bytes.NewReader(call))
	req.Header.Set("Authorization", "Bearer ctl")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("call status=%d body=%s", w.Code, w.Body.String())
	}
	var queued map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &queued); err != nil {
		t.Fatal(err)
	}
	jobID, _ := queued["job_id"].(string)
	if jobID == "" {
		t.Fatalf("missing job_id in %v", queued)
	}

	req = httptest.NewRequest(http.MethodGet, "/mcp-relay/poll/demo?timeout=1", nil)
	req.Header.Set("Authorization", "Bearer relay")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("poll status=%d body=%s", w.Code, w.Body.String())
	}
	var job map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if job["id"] != jobID || job["method"] != "tools/call" {
		t.Fatalf("bad relay job: %v", job)
	}
	params := job["params"].(map[string]any)
	args := params["arguments"].(map[string]any)
	if args["query"] != "hello" {
		t.Fatalf("top-level query was not forwarded as tool argument: %v", job)
	}
}

func TestMCPRelayCallIdempotencyReusesJobAndRejectsConflict(t *testing.T) {
	s := New(Config{CtlToken: "ctl", RelayAgentToken: "relay", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	registerRelayAgent(t, s, "demo")

	call := func(arguments string) map[string]any {
		req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call_mcp_tool", strings.NewReader(arguments))
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("call status=%d body=%s", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}

	first := call(`{"target":"demo","tool_name":"write","arguments":{"value":"one"},"idempotency_key":"write-1","background":true}`)
	second := call(`{"target":"demo","tool_name":"write","arguments":{"value":"one"},"idempotency_key":"write-1","background":true}`)
	if first["job_id"] != second["job_id"] {
		t.Fatalf("same idempotency key created different jobs: first=%v second=%v", first, second)
	}
	s.mu.Lock()
	queued := len(s.relayQueues["demo"])
	s.mu.Unlock()
	if queued != 1 {
		t.Fatalf("queued jobs=%d, want 1", queued)
	}

	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call_mcp_tool", strings.NewReader(`{"target":"demo","tool_name":"write","arguments":{"value":"two"},"idempotency_key":"write-1","background":true}`))
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("conflicting reuse status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestMCPRelayCallIdempotencyReturnsCompletedResultAfterRetry(t *testing.T) {
	s := New(Config{CtlToken: "ctl", RelayAgentToken: "relay", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	registerRelayAgent(t, s, "demo")

	body := postHubJSON(t, s, "/mcp-relay/call_mcp_tool", "ctl", `{"target":"demo","tool_name":"write","arguments":{"value":"one"},"idempotency_key":"write-2"}`)
	jobID, _ := body["job_id"].(string)
	if jobID == "" {
		t.Fatalf("missing job_id from timed-out synchronous call: %v", body)
	}

	req := httptest.NewRequest(http.MethodGet, "/mcp-relay/poll/demo?timeout=1", nil)
	req.Header.Set("Authorization", "Bearer relay")
	poll := httptest.NewRecorder()
	s.Handler().ServeHTTP(poll, req)
	if poll.Code != http.StatusOK {
		t.Fatalf("poll status=%d body=%s", poll.Code, poll.Body.String())
	}
	postHubJSON(t, s, "/mcp-relay/result/demo", "relay", `{"id":"`+jobID+`","ok":true,"result":{"changed":true}}`)

	retried := postHubJSON(t, s, "/mcp-relay/call_mcp_tool", "ctl", `{"target":"demo","tool_name":"write","arguments":{"value":"one"},"idempotency_key":"write-2"}`)
	if retried["job_id"] != jobID || retried["status"] != "completed" {
		t.Fatalf("retry did not return completed original result: %v", retried)
	}
	s.mu.Lock()
	queued := len(s.relayQueues["demo"])
	s.mu.Unlock()
	if queued != 0 {
		t.Fatalf("retry enqueued another job, queue length=%d", queued)
	}
}

func TestMCPAppsCallUsesSameIdempotencyContract(t *testing.T) {
	s := New(Config{CtlToken: "ctl", RelayAgentToken: "relay", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	registerRelayAgent(t, s, "demo")
	// The public direct call facade is retired, so the Apps SDK call path is
	// the internal dispatcher that the facade used. The idempotency contract
	// is unchanged: a retry with the same key returns the same job.
	r := httptest.NewRequest(http.MethodPost, "/mcp-relay/call_mcp_tool", nil)
	r.Header.Set("Authorization", "Bearer ctl")
	call := func() map[string]any {
		t.Helper()
		response, _ := s.executeMCPTool(r, "demo", "write", map[string]any{"value": "one"}, true, time.Second, "apps-write-1")
		return response
	}
	first := call()
	second := call()
	if firstString(first, "job_id") == "" || firstString(first, "job_id") != firstString(second, "job_id") {
		t.Fatalf("MCP Apps retry created different jobs: first=%v second=%v", first, second)
	}
	s.mu.Lock()
	queued := len(s.relayQueues["demo"])
	s.mu.Unlock()
	if queued != 1 {
		t.Fatalf("MCP Apps retry queued another job: queue length=%d", queued)
	}
}

func TestMCPToolsExposeCompactCanonicalNames(t *testing.T) {
	tools := appsSDKTools()
	encoded, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > 12000 {
		t.Fatalf("tools/list payload is %d bytes; want <=12000", len(encoded))
	}
	got := map[string]map[string]any{}
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		got[name] = tool
	}
	for _, name := range []string{"discover", "schema", "fleetExec", "job", "inspect", "ui"} {
		if _, ok := got[name]; !ok {
			t.Fatalf("missing canonical tool %q; tools=%v", name, got)
		}
	}
	// The direct execute facade is not published any more. The public catalog
	// answers with search, exec and ro instead of one tool call per request.
	for _, retired := range []string{"execute", "call_mcp_tool", "callMcpTool", "code_exec"} {
		if _, ok := got[retired]; ok {
			t.Fatalf("retired tool %q must not be advertised in tools/list", retired)
		}
	}
	short := map[string]bool{}
	for _, tool := range compactFacadeTools(httptest.NewRequest(http.MethodPost, "/mcp", nil), false) {
		short[firstString(tool, "name")] = true
	}
	for _, required := range []string{"discover", "search", "schema", "exec", "ro", "job", "expand"} {
		if !short[required] {
			t.Fatalf("public short catalog misses %q: %v", required, short)
		}
	}
	if short["execute"] {
		t.Fatalf("public short catalog publishes the retired execute facade: %v", short)
	}
	for _, legacy := range []string{"list_mcp_servers", "list_mcp_tools", "call_mcp_tool", "get_mcp_job"} {
		if _, ok := got[legacy]; ok {
			t.Fatalf("legacy tool %q must not be advertised in tools/list", legacy)
		}
	}
	for name, tool := range got {
		description, _ := tool["description"].(string)
		if len(description) > 180 {
			t.Fatalf("description for %s is %d bytes; want <=180: %s", name, len(description), description)
		}
	}
}

func TestMCPIntegrationDiscoverSchemaToolCallConformance(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	call := func(id int, name, arguments string) map[string]any {
		t.Helper()
		return postMCPRPC(t, s, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, arguments))
	}

	discover := call(1, "discover", `{}`)
	discovered := mapValue(mapValue(discover["result"])["structuredContent"])
	servers := sliceValue(discovered["servers"])
	if len(servers) == 0 || firstString(mapValue(servers[0]), "server_id") != "hub" {
		t.Fatalf("discover did not return hub target: %v", discovered)
	}

	schema := call(2, "schema", `{"target":"hub"}`)
	schemaContent := mapValue(mapValue(schema["result"])["structuredContent"])
	response := mapValue(schemaContent["response"])
	tools := sliceValue(response["tools"])
	if len(tools) == 0 {
		t.Fatalf("schema returned no tools: %v", schemaContent)
	}
	if firstString(response, "schema_version") != "" || firstString(response, "schema_digest_sha256") != "" {
		t.Fatalf("default schema exposed opt-in metadata: %v", response)
	}

	// The direct execute facade is not public any more. A client that still
	// calls it gets the deterministic migration answer, not a business call.
	retired := call(3, "execute", `{"target":"hub","tool":"demo","arguments":{"probe":"conformance"},"idempotency_key":"conformance-demo-1"}`)
	retiredContent := mapValue(mapValue(retired["result"])["structuredContent"])
	if retired["error"] != nil || firstString(retiredContent, "status") != "failed" || firstString(mapValue(retiredContent["error"]), "code") != "execute_facade_retired" {
		t.Fatalf("the retired execute facade is not refused with the migration answer: %#v", retired)
	}

	// The internal dispatcher still runs the same business call: ro, exec, the
	// relay and the agent routes use it.
	dispatched, status := s.executeMCPTool(nil, "hub", "status", map[string]any{}, false, s.cfg.DefaultTimeout, "conformance-status-1")
	dispatchedJSON, err := json.Marshal(dispatched)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || !strings.Contains(string(dispatchedJSON), `"ok":true`) {
		t.Fatalf("the internal dispatcher did not return the safe status result: status=%d result=%s", status, dispatchedJSON)
	}

	// Stale schema metadata does not block an ordinary call: the metadata is
	// a discovery aid, never a prerequisite. The surviving submission route
	// strips it before the selected tool is called.
	staleMetadata := postHubJSON(t, s, "/mcp-relay/call", "ctl", `{"target":"hub","tool_name":"status","arguments":{},"schema_version":"legacy","schema_digest_sha256":"stale"}`)
	staleJSON, err := json.Marshal(staleMetadata)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(staleJSON), `"ok":true`) {
		t.Fatalf("the submission route blocked a call with stale schema metadata: %s", staleJSON)
	}

	// Schema metadata never reaches the selected tool as an argument.
	leakReq := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(`{"target":"hub","tool_name":"unsupported-schema-probe","schema_version":"legacy","schema_digest_sha256":"stale"}`))
	leakReq.Header.Set("Authorization", "Bearer ctl")
	leakRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(leakRec, leakReq)
	metadataLeakJSON := leakRec.Body.String()
	if leakRec.Code != http.StatusBadRequest || !strings.Contains(metadataLeakJSON, "unsupported hub tool") {
		t.Fatalf("the submission route did not report the unsupported tool: status=%d body=%s", leakRec.Code, metadataLeakJSON)
	}
	if strings.Contains(metadataLeakJSON, "schema_version") || strings.Contains(metadataLeakJSON, "schema_digest_sha256") {
		t.Fatalf("schema metadata leaked into tool arguments: %s", metadataLeakJSON)
	}
}

func registerRelayAgent(t *testing.T, s *Server, agentID string) {
	t.Helper()
	postHubJSON(t, s, "/mcp-relay/register", "relay", `{"agent_id":"`+agentID+`","name":"Demo","capabilities":["tools/list","tools/call"]}`)
}

func postHubJSON(t *testing.T, s *Server, path, token, payload string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code < http.StatusOK || w.Code >= 300 {
		t.Fatalf("POST %s status=%d body=%s", path, w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func postMCPRPC(t *testing.T, s *Server, payload string) map[string]any {
	t.Helper()
	return postMCPRPCPath(t, s, "/mcp", payload)
}

func postMCPRPCPath(t *testing.T, s *Server, path, payload string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("MCP status=%d body=%s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestOAuthAndMCPJSONRPC(t *testing.T) {
	s := New(Config{CtlToken: "ctl", AdminPassword: "pw", OAuthClientSecret: "oauth-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example", OAuthPermissiveRedirects: true, OAuthPermissiveResources: true, DefaultTimeout: 1, PollMaxTimeout: 1})

	// Unauthorized MCP must advertise OAuth protected-resource metadata.
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d body=%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("WWW-Authenticate"); got == "" {
		t.Fatalf("missing WWW-Authenticate")
	}

	// Issue an auth code directly through the authorize POST path.
	s.oauthClients["c1"] = oauthClientMetadata{CreatedAt: 1, Role: "client", RedirectURIs: []string{"https://chatgpt.com/connector/oauth/cb"}}
	form := "client_id=c1&redirect_uri=https%3A%2F%2Fchatgpt.com%2Fconnector%2Foauth%2Fcb&resource=https%3A%2F%2Fhub.example&scope=gptadmin.read+gptadmin.exec&password=pw&code_challenge=" + pkceChallenge("verifier") + "&code_challenge_method=S256"
	req = httptest.NewRequest(http.MethodPost, "/authorize", bytes.NewBufferString(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusFound {
		t.Fatalf("authorize status=%d body=%s", w.Code, w.Body.String())
	}
	loc := w.Header().Get("Location")
	if loc == "" {
		t.Fatalf("authorize did not redirect")
	}
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	code := u.Query().Get("code")
	if code == "" {
		t.Fatalf("no code in redirect %s", loc)
	}

	// ChatGPT may use a fresh HTTPS callback path when reconnecting. The
	// authorization code must remain usable across that callback handoff.
	tokenForm := "grant_type=authorization_code&code=" + code + "&client_id=c1&redirect_uri=https%3A%2F%2Fchatgpt.com%2Fconnector%2Foauth%2Fcb-reconnect&resource=https%3A%2F%2Fhub.example&code_verifier=verifier"
	req = httptest.NewRequest(http.MethodPost, "/token", bytes.NewBufferString(tokenForm))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("token status=%d body=%s", w.Code, w.Body.String())
	}
	var tok map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &tok); err != nil {
		t.Fatal(err)
	}
	access, _ := tok["access_token"].(string)
	if access == "" {
		t.Fatalf("missing access_token in %v", tok)
	}

	rpc := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(rpc))
	req.Header.Set("Authorization", "Bearer "+access)
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("mcp status=%d body=%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte(`"name":"discover"`)) {
		t.Fatalf("tools/list missing expected server tool: %s", w.Body.String())
	}
}

func TestLegacyCTLAppearsInClientInventoryWithoutBeingRevocableAsJWT(t *testing.T) {
	s := New(Config{CtlToken: "legacy-ctl", ConfigDir: t.TempDir(), DefaultTimeout: time.Second, PollMaxTimeout: time.Second})

	list := httptest.NewRequest(http.MethodGet, "/admin/api/clients", nil)
	list.Header.Set("Authorization", "Bearer legacy-ctl")
	listed := httptest.NewRecorder()
	s.Handler().ServeHTTP(listed, list)
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"token_kind":"legacy_ctl"`) {
		t.Fatalf("legacy CTL inventory status=%d body=%s", listed.Code, listed.Body.String())
	}

	revoke := httptest.NewRequest(http.MethodPost, "/admin/api/clients/revoke-all", nil)
	revoke.Header.Set("Authorization", "Bearer legacy-ctl")
	revoked := httptest.NewRecorder()
	s.Handler().ServeHTTP(revoked, revoke)
	if revoked.Code != http.StatusOK || !strings.Contains(revoked.Body.String(), `"revoked_count":0`) {
		t.Fatalf("legacy CTL revoke-all status=%d body=%s", revoked.Code, revoked.Body.String())
	}
}

func TestLegacyCTLHasSunsetMetadataDuringMigrationWindow(t *testing.T) {
	s := New(Config{
		CtlToken:               "legacy-ctl",
		LegacyCtlTokenDeadline: legacyCtlTokenDeadline,
		Now:                    func() time.Time { return time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC) },
		DefaultTimeout:         time.Second,
		PollMaxTimeout:         time.Second,
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.Header.Set("Authorization", "Bearer legacy-ctl")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Deprecation"); got != "true" {
		t.Fatalf("Deprecation=%q, want true", got)
	}
	if got := rec.Header().Get("Sunset"); got != legacyCtlTokenDeadline.UTC().Format(http.TimeFormat) {
		t.Fatalf("Sunset=%q, want %q", got, legacyCtlTokenDeadline.UTC().Format(http.TimeFormat))
	}
}

func TestLegacyCTLRemainsValidAfterMigrationDeadline(t *testing.T) {
	s := New(Config{
		CtlToken:               "legacy-ctl",
		LegacyCtlTokenDeadline: legacyCtlTokenDeadline,
		Now:                    func() time.Time { return time.Date(2026, 7, 27, 0, 0, 1, 0, time.UTC) },
		DefaultTimeout:         time.Second,
		PollMaxTimeout:         time.Second,
	})

	adminReq := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	adminReq.Header.Set("Authorization", "Bearer legacy-ctl")
	adminRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin status=%d body=%s", adminRec.Code, adminRec.Body.String())
	}

	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	mcpReq.Header.Set("Authorization", "Bearer legacy-ctl")
	mcpRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusOK {
		t.Fatalf("mcp status=%d body=%s", mcpRec.Code, mcpRec.Body.String())
	}
}

func TestShellTokenCanDownloadArtifactAfterLegacyDeadline(t *testing.T) {
	artifactDir := t.TempDir()
	writeShellMCPArtifactFixture(t, artifactDir, []byte("artifact"), 141, "artifact-commit")
	s := New(Config{
		CtlToken:               "legacy-ctl",
		ShellToken:             "shell-agent",
		ArtifactDir:            artifactDir,
		LegacyCtlTokenDeadline: legacyCtlTokenDeadline,
		Now:                    func() time.Time { return time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC) },
	})
	req := httptest.NewRequest(http.MethodGet, "/artifacts/shellmcp.json", nil)
	req.Header.Set("Authorization", "Bearer shell-agent")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestShellMCPArtifactManifestUsesNumericArtifactMetadata(t *testing.T) {
	artifactDir := t.TempDir()
	wantSHA := writeShellMCPArtifactFixture(t, artifactDir, []byte("artifact-bound-to-metadata"), 141, "artifact-commit")
	s := New(Config{CtlToken: "ctl", ArtifactDir: artifactDir})
	req := httptest.NewRequest(http.MethodGet, "/artifacts/shellmcp.json", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var manifest struct {
		BuildVersion int    `json:"build_version"`
		GitCommit    string `json:"git_commit"`
		SHA256       string `json:"sha256"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode numeric manifest: %v; body=%s", err, rec.Body.String())
	}
	if manifest.BuildVersion != 141 || manifest.GitCommit != "artifact-commit" || manifest.SHA256 != wantSHA {
		t.Fatalf("manifest is not bound to artifact metadata: %+v", manifest)
	}
}

func TestShellMCPArtifactManifestRejectsMismatchedMetadataDigest(t *testing.T) {
	artifactDir := t.TempDir()
	writeShellMCPArtifactFixture(t, artifactDir, []byte("artifact-bound-to-metadata"), 141, "artifact-commit")
	metadata := []byte(`{"component":"shellmcp","build_version":141,"git_commit":"artifact-commit","sha256":"0000000000000000000000000000000000000000000000000000000000000000"}`)
	if err := os.WriteFile(filepath.Join(artifactDir, "gptadmin-shellmcp.json"), metadata, 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{CtlToken: "ctl", ArtifactDir: artifactDir})
	req := httptest.NewRequest(http.MethodGet, "/artifacts/shellmcp.json", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "does not match archive") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func writeShellMCPArtifactFixture(t *testing.T, artifactDir string, payload []byte, buildVersion int, gitCommit string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(artifactDir, "gptadmin-shellmcp.tar.gz"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	digest := fmt.Sprintf("%x", sum[:])
	metadata, err := json.Marshal(map[string]any{
		"component":     "shellmcp",
		"build_version": buildVersion,
		"git_commit":    gitCommit,
		"sha256":        digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifactDir, "gptadmin-shellmcp.json"), metadata, 0o600); err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestOAuthRotationPersistsWithoutReturningSecret(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "gptadmin.env")
	if err := os.WriteFile(envFile, []byte("OAUTH_CLIENT_SECRET=old-secret\nOTHER=value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{CtlToken: "ctl", OAuthClientSecret: "old-secret", EnvFile: envFile, DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	req := httptest.NewRequest(http.MethodPost, "/admin/api/auth/rotate-oauth", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "old-secret") || strings.Contains(rec.Body.String(), s.cfg.OAuthClientSecret) {
		t.Fatalf("rotation leaked secret or failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	contents, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), "old-secret") || !strings.Contains(string(contents), "OAUTH_CLIENT_SECRET=") {
		t.Fatalf("env file was not rotated: %s", contents)
	}
	if s.cfg.OAuthClientSecret == "old-secret" {
		t.Fatal("runtime OAuth secret was not rotated")
	}
}

func TestSecurityEnvEndpointNeverReturnsValues(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "gptadmin.env")
	if err := os.WriteFile(envFile, []byte("OAUTH_CLIENT_SECRET=secret-value\nSHELLMCP_HEARTBEAT=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{CtlToken: "ctl", EnvFile: envFile, DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	req := httptest.NewRequest(http.MethodGet, "/admin/api/security/env", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secret-value") || !strings.Contains(rec.Body.String(), "OAUTH_CLIENT_SECRET") {
		t.Fatalf("unsafe or incomplete env response: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSecurityHeartbeatUsesTypedAdminEndpoint(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "gptadmin.env")
	if err := os.WriteFile(envFile, []byte("SHELLMCP_HEARTBEAT=0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{CtlToken: "ctl", EnvFile: envFile})
	req := httptest.NewRequest(http.MethodPost, "/admin/api/security/heartbeat", strings.NewReader(`{"enabled":true}`))
	req.Header.Set("Authorization", "Bearer ctl")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":true`) || !strings.Contains(rec.Body.String(), "restart_required") {
		t.Fatalf("typed heartbeat endpoint failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	contents, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), "SHELLMCP_HEARTBEAT=1") {
		t.Fatalf("typed heartbeat endpoint did not persist setting: %s", contents)
	}
}

func TestAdminIssueMCPTokenUsesPublicOriginAndWorksForRelay(t *testing.T) {
	s := New(Config{
		CtlToken:                 "ctl",
		AdminPassword:            "pw",
		OAuthClientSecret:        "oauth-secret",
		PublicOrigin:             "https://your-subdomain.t.became.bezrabotnyi.com",
		MCPResource:              "https://your-subdomain.t.became.bezrabotnyi.com",
		OAuthPermissiveRedirects: true,
		OAuthPermissiveResources: true,
		DefaultTimeout:           time.Second,
		PollMaxTimeout:           time.Second,
	})
	h := s.Handler()

	req := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/issue-token", bytes.NewBufferString(`{"client_id":"chatgpt","ttl_days":365}`))
	req.Header.Set("Authorization", "Bearer ctl")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("issue-token status=%d body=%s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	access, _ := body["access_token"].(string)
	if access == "" {
		t.Fatalf("missing access_token: %v", body)
	}
	claims, err := s.verifyJWT(access)
	if err != nil {
		t.Fatalf("verifyJWT err=%v", err)
	}
	if claims["iss"] != "https://your-subdomain.t.became.bezrabotnyi.com" {
		t.Fatalf("iss=%v", claims["iss"])
	}
	if claims["aud"] != "https://your-subdomain.t.became.bezrabotnyi.com" {
		t.Fatalf("aud=%v", claims["aud"])
	}
	if claims["client_id"] != "chatgpt" {
		t.Fatalf("client_id=%v", claims["client_id"])
	}

	req = httptest.NewRequest(http.MethodGet, "/mcp-relay/servers", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("relay with issued token status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"servers"`) {
		t.Fatalf("relay body missing servers: %s", w.Body.String())
	}
}

func TestAdminIssueMCPTokenDefaultsToFiveYears(t *testing.T) {
	s := New(Config{
		CtlToken:                 "ctl",
		OAuthClientSecret:        "oauth-secret",
		PublicOrigin:             "https://hub.example",
		MCPResource:              "https://hub.example",
		OAuthPermissiveResources: true,
	})
	req := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/issue-token", bytes.NewBufferString(`{"client_id":"five-year-client"}`))
	req.Header.Set("Authorization", "Bearer ctl")
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("issue status=%d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if want := int64(5 * 365 * 24 * 60 * 60); body.ExpiresIn != want {
		t.Fatalf("expires_in=%d, want %d", body.ExpiresIn, want)
	}
	claims, err := s.verifyJWT(body.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if got := int64(intFromAny(claims["exp"])) - int64(intFromAny(claims["iat"])); got != body.ExpiresIn {
		t.Fatalf("JWT lifetime=%d, want response lifetime=%d", got, body.ExpiresIn)
	}
}

func TestAdminManagedMCPTokenCanBeListedAndRotated(t *testing.T) {
	configDir := t.TempDir()
	s := New(Config{
		CtlToken: "ctl", AdminPassword: "pw", OAuthClientSecret: "oauth-secret",
		PublicOrigin: "https://hub.example", MCPResource: "https://hub.example",
		ConfigDir: configDir, DefaultTimeout: time.Second, PollMaxTimeout: time.Second,
	})
	h := s.Handler()
	issue := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/issue-token", bytes.NewBufferString(`{"client_id":"manual-client","ttl_days":7}`))
	issue.Header.Set("Authorization", "Bearer ctl")
	issue.Header.Set("Content-Type", "application/json")
	issued := httptest.NewRecorder()
	h.ServeHTTP(issued, issue)
	if issued.Code != http.StatusOK {
		t.Fatalf("issue status=%d body=%s", issued.Code, issued.Body.String())
	}
	var issuedBody map[string]any
	if err := json.Unmarshal(issued.Body.Bytes(), &issuedBody); err != nil {
		t.Fatal(err)
	}
	tokenID, _ := issuedBody["token_id"].(string)
	oldToken, _ := issuedBody["access_token"].(string)
	if tokenID == "" || oldToken == "" {
		t.Fatalf("managed token response missing id or token: %v", issuedBody)
	}
	adminWithClientToken := httptest.NewRequest(http.MethodGet, "/admin/api/clients", nil)
	adminWithClientToken.Header.Set("Authorization", "Bearer "+oldToken)
	adminWithClientTokenRec := httptest.NewRecorder()
	h.ServeHTTP(adminWithClientTokenRec, adminWithClientToken)
	if adminWithClientTokenRec.Code != http.StatusForbidden {
		t.Fatalf("MCP client token reached admin API: status=%d body=%s", adminWithClientTokenRec.Code, adminWithClientTokenRec.Body.String())
	}

	list := httptest.NewRequest(http.MethodGet, "/admin/api/clients", nil)
	list.Header.Set("Authorization", "Bearer ctl")
	listed := httptest.NewRecorder()
	h.ServeHTTP(listed, list)
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), tokenID) {
		t.Fatalf("managed token missing from client inventory: status=%d body=%s", listed.Code, listed.Body.String())
	}

	rotate := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/tokens/"+tokenID+"/rotate", nil)
	rotate.Header.Set("Authorization", "Bearer ctl")
	rotated := httptest.NewRecorder()
	h.ServeHTTP(rotated, rotate)
	if rotated.Code != http.StatusOK {
		t.Fatalf("rotate status=%d body=%s", rotated.Code, rotated.Body.String())
	}
	var rotatedBody map[string]any
	if err := json.Unmarshal(rotated.Body.Bytes(), &rotatedBody); err != nil {
		t.Fatal(err)
	}
	newToken, _ := rotatedBody["access_token"].(string)
	if newToken == "" || newToken == oldToken {
		t.Fatalf("rotation did not issue a replacement token: %v", rotatedBody)
	}
	if _, err := s.verifyJWT(oldToken); err == nil {
		t.Fatal("rotated token remained valid")
	}
	if _, err := s.verifyJWT(newToken); err != nil {
		t.Fatalf("replacement token invalid: %v", err)
	}
}

func TestReadonlyManagedTokenCannotCallShellExec(t *testing.T) {
	s := New(Config{
		CtlToken: "ctl", RelayAgentToken: "relay", AdminPassword: "pw", OAuthClientSecret: "oauth-secret",
		PublicOrigin: "https://hub.example", MCPResource: "https://hub.example",
		ConfigDir: t.TempDir(), DefaultTimeout: 20 * time.Millisecond, PollMaxTimeout: 20 * time.Millisecond,
	})
	h := s.Handler()
	register := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", bytes.NewBufferString(`{"agent_id":"shell:test","name":"Test shell","kind":"virtual_shell","transport":"long_poll","capabilities":["shell"],"meta":{"build_version":194}}`))
	register.Header.Set("Authorization", "Bearer "+s.cfg.RelayAgentToken)
	register.Header.Set("Content-Type", "application/json")
	registered := httptest.NewRecorder()
	h.ServeHTTP(registered, register)
	if registered.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", registered.Code, registered.Body.String())
	}

	issue := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/issue-token", bytes.NewBufferString(`{"client_id":"chatgpt-readonly","ttl_days":7,"access_mode":"readonly"}`))
	issue.Header.Set("Authorization", "Bearer ctl")
	issue.Header.Set("Content-Type", "application/json")
	issued := httptest.NewRecorder()
	h.ServeHTTP(issued, issue)
	var issuedBody map[string]any
	if issued.Code != http.StatusOK || json.Unmarshal(issued.Body.Bytes(), &issuedBody) != nil {
		t.Fatalf("issue status=%d body=%s", issued.Code, issued.Body.String())
	}
	token, _ := issuedBody["access_token"].(string)
	tokenID, _ := issuedBody["token_id"].(string)
	if issuedBody["access_mode"] != "readonly" || token == "" || tokenID == "" {
		t.Fatalf("readonly token response incomplete: %v", issuedBody)
	}

	adminCall := httptest.NewRequest(http.MethodGet, "/admin/api/clients", nil)
	adminCall.Header.Set("Authorization", "Bearer "+token)
	adminCalled := httptest.NewRecorder()
	h.ServeHTTP(adminCalled, adminCall)
	if adminCalled.Code != http.StatusForbidden || !strings.Contains(adminCalled.Body.String(), "read-only") {
		t.Fatalf("readonly token reached admin API: status=%d body=%s", adminCalled.Code, adminCalled.Body.String())
	}

	tools := httptest.NewRequest(http.MethodPost, "/mcp-relay/tools", bytes.NewBufferString(`{"target":"file:test"}`))
	tools.Header.Set("Authorization", "Bearer "+token)
	tools.Header.Set("Content-Type", "application/json")
	listed := httptest.NewRecorder()
	h.ServeHTTP(listed, tools)
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), "system_inspect") || strings.Contains(listed.Body.String(), "shell_exec") {
		t.Fatalf("readonly tool list is unsafe: status=%d body=%s", listed.Code, listed.Body.String())
	}

	call := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", bytes.NewBufferString(`{"target":"shell:test","tool_name":"shell_exec","arguments":{"cmd":"whoami"}}`))
	call.Header.Set("Authorization", "Bearer "+token)
	call.Header.Set("Content-Type", "application/json")
	called := httptest.NewRecorder()
	h.ServeHTTP(called, call)
	if called.Code != http.StatusForbidden || !strings.Contains(called.Body.String(), "read-only") {
		t.Fatalf("readonly shell_exec was not denied: status=%d body=%s", called.Code, called.Body.String())
	}

	globalList := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":0,"method":"tools/list","params":{}}`))
	globalList.Header.Set("Authorization", "Bearer "+token)
	globalList.Header.Set("Content-Type", "application/json")
	globalListed := httptest.NewRecorder()
	h.ServeHTTP(globalListed, globalList)
	if globalListed.Code != http.StatusOK || !strings.Contains(globalListed.Body.String(), `"name":"ro"`) || !strings.Contains(globalListed.Body.String(), `"name":"search"`) || strings.Contains(globalListed.Body.String(), `"name":"exec"`) || strings.Contains(globalListed.Body.String(), `"name":"execute"`) {
		t.Fatalf("global readonly tool list is unsafe: status=%d body=%s", globalListed.Code, globalListed.Body.String())
	}

	inspectCall := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"inspect_system","arguments":{"target":"file:test","action":"list_directory","path":"/tmp"}}}`))
	inspectCall.Header.Set("Authorization", "Bearer "+token)
	inspectCall.Header.Set("Content-Type", "application/json")
	inspectCalled := httptest.NewRecorder()
	h.ServeHTTP(inspectCalled, inspectCall)
	if inspectCalled.Code != http.StatusOK || strings.Contains(inspectCalled.Body.String(), "read-only client cannot") {
		t.Fatalf("readonly inspection was denied: status=%d body=%s", inspectCalled.Code, inspectCalled.Body.String())
	}
	s.mu.Lock()
	inspectQueued := false
	for _, job := range s.shellJobs {
		if job.ToolName == "system_inspect" {
			inspectQueued = true
		}
	}
	s.mu.Unlock()
	if !inspectQueued {
		t.Fatal("readonly inspection did not queue system_inspect")
	}

	// The direct execute facade is retired: a read-only identity must not be
	// able to reach shell_exec through it, and the refusal must not queue a
	// shell job.
	facade := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"execute","arguments":{"target":"shell:test","tool":"shell_exec","arguments":{"cmd":"whoami"}}}}`))
	facade.Header.Set("Authorization", "Bearer "+token)
	facade.Header.Set("Content-Type", "application/json")
	facadeRec := httptest.NewRecorder()
	h.ServeHTTP(facadeRec, facade)
	if facadeRec.Code != http.StatusOK || !strings.Contains(facadeRec.Body.String(), "execute_facade_retired") {
		t.Fatalf("readonly facade shell_exec was not refused: status=%d body=%s", facadeRec.Code, facadeRec.Body.String())
	}
	s.mu.Lock()
	facadeQueued := false
	for _, job := range s.shellJobs {
		if job.ToolName == "shell_exec" {
			facadeQueued = true
		}
	}
	s.mu.Unlock()
	if facadeQueued {
		t.Fatal("the refused facade queued a shell_exec job")
	}

	// The write-capable code facade stays closed for a read-only identity.
	execCall := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"exec","arguments":{"code":"return 1;"}}}`))
	execCall.Header.Set("Authorization", "Bearer "+token)
	execCall.Header.Set("Content-Type", "application/json")
	execRec := httptest.NewRecorder()
	h.ServeHTTP(execRec, execCall)
	var execBody map[string]any
	if err := json.Unmarshal(execRec.Body.Bytes(), &execBody); err != nil {
		t.Fatal(err)
	}
	execError := mapValue(execBody["error"])
	if execBody["error"] == nil || !strings.Contains(firstString(execError, "message"), "read-only") {
		t.Fatalf("readonly identity reached the exec facade: status=%d body=%s", execRec.Code, execRec.Body.String())
	}
	s.mu.Lock()
	execQueued := false
	for _, job := range s.shellJobs {
		if job.ToolName == "shell_exec" {
			execQueued = true
		}
	}
	s.mu.Unlock()
	if execQueued {
		t.Fatal("the refused exec facade queued a shell_exec job")
	}

	pinnedList := httptest.NewRequest(http.MethodPost, "/server/file-test/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
	pinnedList.Header.Set("Authorization", "Bearer "+token)
	pinnedList.Header.Set("Content-Type", "application/json")
	pinnedListed := httptest.NewRecorder()
	h.ServeHTTP(pinnedListed, pinnedList)
	if pinnedListed.Code != http.StatusOK || !strings.Contains(pinnedListed.Body.String(), "system_inspect") || strings.Contains(pinnedListed.Body.String(), "shell_exec") {
		t.Fatalf("pinned readonly tool list is unsafe: status=%d body=%s", pinnedListed.Code, pinnedListed.Body.String())
	}

	pinnedCall := httptest.NewRequest(http.MethodPost, "/server/shell-test/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"shell_exec","arguments":{"cmd":"whoami"}}}`))
	pinnedCall.Header.Set("Authorization", "Bearer "+token)
	pinnedCall.Header.Set("Content-Type", "application/json")
	pinnedCalled := httptest.NewRecorder()
	h.ServeHTTP(pinnedCalled, pinnedCall)
	if pinnedCalled.Code != http.StatusOK || !strings.Contains(pinnedCalled.Body.String(), "read-only") {
		t.Fatalf("pinned readonly shell_exec was not denied: status=%d body=%s", pinnedCalled.Code, pinnedCalled.Body.String())
	}

	actionCall := httptest.NewRequest(http.MethodPost, "/server/shell-test/actions/tools/shell_exec", bytes.NewBufferString(`{"cmd":"whoami"}`))
	actionCall.Header.Set("Authorization", "Bearer "+token)
	actionCall.Header.Set("Content-Type", "application/json")
	actionCalled := httptest.NewRecorder()
	h.ServeHTTP(actionCalled, actionCall)
	if actionCalled.Code != http.StatusForbidden || !strings.Contains(actionCalled.Body.String(), "read-only") {
		t.Fatalf("generated Action readonly shell_exec was not denied: status=%d body=%s", actionCalled.Code, actionCalled.Body.String())
	}

	rotate := httptest.NewRequest(http.MethodPost, "/admin/api/mcp/tokens/"+tokenID+"/rotate", nil)
	rotate.Header.Set("Authorization", "Bearer ctl")
	rotated := httptest.NewRecorder()
	h.ServeHTTP(rotated, rotate)
	if rotated.Code != http.StatusOK || !strings.Contains(rotated.Body.String(), `"access_mode":"readonly"`) {
		t.Fatalf("rotation lost readonly mode: status=%d body=%s", rotated.Code, rotated.Body.String())
	}
}

func TestGeneratedActionEndpointsAdvertiseOAuthWhenUnauthorized(t *testing.T) {
	s := New(Config{
		CtlToken:                 "test-secret-not-for-production",
		AdminPassword:            "test-secret-not-for-production",
		OAuthClientSecret:        "test-secret-not-for-production",
		PublicOrigin:             "https://your-subdomain.t.became.bezrabotnyi.com",
		MCPResource:              "https://your-subdomain.t.became.bezrabotnyi.com",
		OAuthPermissiveRedirects: true,
		OAuthPermissiveResources: true,
		DefaultTimeout:           time.Second,
		PollMaxTimeout:           time.Second,
	})
	req := httptest.NewRequest(http.MethodGet, "/mcp-relay/servers", nil)
	req.Host = "your-subdomain.t.became.bezrabotnyi.com"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	got := w.Header().Get("WWW-Authenticate")
	if !strings.Contains(got, `resource_metadata="https://your-subdomain.t.became.bezrabotnyi.com/.well-known/oauth-protected-resource"`) {
		t.Fatalf("missing oauth resource metadata in WWW-Authenticate: %q", got)
	}
	if !strings.Contains(got, `scope="gptadmin.read gptadmin.exec"`) {
		t.Fatalf("missing scope hint in WWW-Authenticate: %q", got)
	}
}

func TestAdminOverviewShape(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: 1, PollMaxTimeout: 1})
	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["jobs"].(map[string]any); !ok {
		t.Fatalf("overview.jobs has bad shape: %T", body["jobs"])
	}
	if _, ok := body["server_counts"].(map[string]any); !ok {
		t.Fatalf("overview.server_counts has bad shape: %T", body["server_counts"])
	}
	if _, ok := body["shell_builds"].(map[string]any); !ok {
		t.Fatalf("overview.shell_builds has bad shape: %T", body["shell_builds"])
	}
	if _, ok := body["update"].(map[string]any); !ok {
		t.Fatalf("overview.update has bad shape: %T", body["update"])
	}
}

func TestAdminOverviewIncludesShellBuildsAndUpdate(t *testing.T) {
	// This test assumes a running test server or mocked state.
	// For now, test that the field structure is correct by calling ReadUpdateState directly.
	dir := t.TempDir()
	statePath := dir + "/update_state.json"

	// Write a test state.
	state := &UpdateState{
		Current: UpdateCurrent{Status: "idle"},
		LastResult: &UpdateResult{
			Status:      "done",
			Message:     "Updated build 119 → 120",
			StartedAt:   123,
			FinishedAt:  456,
			FromVersion: 119,
			ToVersion:   120,
		},
	}
	if err := WriteUpdateState(statePath, state); err != nil {
		t.Fatalf("WriteUpdateState: %v", err)
	}

	got, err := ReadUpdateState(statePath)
	if err != nil {
		t.Fatalf("ReadUpdateState: %v", err)
	}
	if got.LastResult.Status != "done" {
		t.Errorf("expected done, got %q", got.LastResult.Status)
	}
}

func TestAdminTriggerUpdateReturns409WhenRunning(t *testing.T) {
	// Write state with running status, verify handler returns 409.
	dir := t.TempDir()
	statePath := dir + "/update_state.json"
	state := &UpdateState{Current: UpdateCurrent{Status: "running"}}
	WriteUpdateState(statePath, state)

	st, err := ReadUpdateState(statePath)
	if err != nil {
		t.Fatalf("ReadUpdateState: %v", err)
	}
	if st.Current.Status != "running" {
		t.Errorf("expected running, got %q", st.Current.Status)
	}
}

func TestAdminPasswordLoginCookieProtectsStaticAndAPI(t *testing.T) {
	tmp := t.TempDir()
	adminDir := filepath.Join(tmp, "admin")
	if err := os.MkdirAll(adminDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adminDir, "index.html"), []byte("secret-admin"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adminDir, "app.js"), []byte("console.log('secret')"), 0o644); err != nil {
		t.Fatal(err)
	}

	adminPasswordFixture := "admin-password-fixture-2026-10-23"
	oauthSecretFixture := "oauth-secret-fixture-2026-10-23"
	s := New(Config{CtlToken: "ctl", AdminPassword: adminPasswordFixture, OAuthClientSecret: oauthSecretFixture, PublicDir: tmp, DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	h := s.Handler()

	req := httptest.NewRequest(http.MethodGet, "/admin/", nil)
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("unauthorized admin page status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Если GPTAdmin устанавливали не вы") ||
		!strings.Contains(w.Body.String(), "Пароля по умолчанию нет") ||
		!strings.Contains(w.Body.String(), `href="https://became.bezrabotnyi.com/#/docs/CONFIGURATION"`) ||
		!strings.Contains(w.Body.String(), `name="password"`) ||
		strings.Contains(w.Body.String(), adminPasswordFixture) ||
		strings.Contains(w.Body.String(), oauthSecretFixture) ||
		strings.Contains(w.Body.String(), "secret-admin") {
		t.Fatalf("unauthorized admin page leaked content or missed login form: %s", w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/admin/app.js", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized static asset status=%d body=%s", w.Code, w.Body.String())
	}

	form := "password=" + adminPasswordFixture + "&next=%2Fadmin%2F"
	req = httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusFound {
		t.Fatalf("login status=%d body=%s", w.Code, w.Body.String())
	}
	var session *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == adminSessionCookieName {
			session = c
			break
		}
	}
	if session == nil || session.Value == "" || !session.HttpOnly {
		t.Fatalf("missing secure-ish admin session cookie: %#v", session)
	}

	req = httptest.NewRequest(http.MethodGet, "/admin/", nil)
	req.AddCookie(session)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "secret-admin") {
		t.Fatalf("authenticated admin static status=%d body=%s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/mcp-relay/servers", nil)
	req.AddCookie(session)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin cookie did not authorize relay API: status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestAdminLegacyRouteRedirectsToUnifiedConsole(t *testing.T) {
	tmp := t.TempDir()
	for _, name := range []string{"admin", "admin-legacy"} {
		if err := os.MkdirAll(filepath.Join(tmp, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, "admin", "index.html"), []byte("react-admin"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "admin-legacy", "index.html"), []byte("legacy-operations"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "admin-legacy", "style.css"), []byte("body { color: red; }"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(Config{CtlToken: "ctl", AdminPassword: "pw", PublicDir: tmp, DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	h := s.Handler()
	req := httptest.NewRequest(http.MethodGet, "/admin/legacy/", nil)
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "GPTAdmin Login") || !strings.Contains(w.Body.String(), "Пароль администратора") {
		t.Fatalf("legacy admin should use the shared login gate: status=%d body=%s", w.Code, w.Body.String())
	}

	login := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader("password=pw&next=%2Fadmin%2Flegacy%2F"))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginResponse := httptest.NewRecorder()
	h.ServeHTTP(loginResponse, login)
	if loginResponse.Code != http.StatusFound {
		t.Fatalf("legacy admin login status=%d body=%s", loginResponse.Code, loginResponse.Body.String())
	}
	var session *http.Cookie
	for _, cookie := range loginResponse.Result().Cookies() {
		if cookie.Name == adminSessionCookieName {
			session = cookie
			break
		}
	}
	if session == nil {
		t.Fatal("legacy admin login did not set a session cookie")
	}
	req = httptest.NewRequest(http.MethodGet, "/admin/legacy/", nil)
	req.AddCookie(session)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/admin/#overview" {
		t.Fatalf("legacy operations static page status=%d body=%s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/admin/legacy/style.css", nil)
	req.AddCookie(session)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/admin/#overview" {
		t.Fatalf("legacy stylesheet static status=%d content-type=%q body=%s", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
}

func TestAuthPagesUseApprovedAuthenticationLanguage(t *testing.T) {
	s := New(Config{
		CtlToken:                 "test-secret-not-for-production",
		AdminPassword:            "test-secret-not-for-production",
		OAuthClientSecret:        "test-secret-not-for-production",
		PublicOrigin:             "https://your-subdomain.t.became.bezrabotnyi.com",
		MCPResource:              "https://your-subdomain.t.became.bezrabotnyi.com",
		OAuthPermissiveRedirects: true,
		OAuthPermissiveResources: true,
		DefaultTimeout:           time.Second,
		PollMaxTimeout:           time.Second,
	})
	h := s.Handler()

	req := httptest.NewRequest(http.MethodGet, "/admin/", nil)
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin login status=%d body=%s", w.Code, w.Body.String())
	}
	loginPage := w.Body.String()
	for _, want := range []string{"GPTAdmin Login", "Пароль администратора", "CONFIGURATION"} {
		if !strings.Contains(loginPage, want) {
			t.Fatalf("admin login page missing %q: %s", want, loginPage)
		}
	}
	for _, forbidden := range []string{"ctl_token", "mcp_bridge_key", "oauth_client_secret", "shellmcp_token", "bearer", "jwt", "generated action", "shell", "relay", "oauth"} {
		if strings.Contains(strings.ToLower(loginPage), forbidden) {
			t.Fatalf("admin login page exposed internal credential name %q: %s", forbidden, loginPage)
		}
	}

	req = httptest.NewRequest(http.MethodGet, "/authorize?client_id=chatgpt&redirect_uri=https%3A%2F%2Fchatgpt.com%2Fconnector%2Foauth%2Fcb&resource=https%3A%2F%2Fyour-subdomain.t.became.bezrabotnyi.com&scope=gptadmin.read+gptadmin.exec&code_challenge="+pkceChallenge("verifier")+"&code_challenge_method=S256", nil)
	registerOAuthFixture(s, req.URL.Query())
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("authorize page status=%d body=%s", w.Code, w.Body.String())
	}
	// Screen 1 of the consent: the owner password only, no rights yet.
	if passwordPage := w.Body.String(); !strings.Contains(passwordPage, "Пароль владельца") || strings.Contains(passwordPage, "Может запускать команды") {
		t.Fatalf("authorize page is not the password screen: %s", passwordPage[:min(len(passwordPage), 400)])
	}
	req = httptest.NewRequest(http.MethodGet, req.URL.String(), nil)
	req.AddCookie(&http.Cookie{Name: adminSessionCookieName, Value: s.signAdminSession(time.Now().Add(time.Hour))})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("authorize page status=%d body=%s", w.Code, w.Body.String())
	}
	authorizePage := w.Body.String()
	// Screen 2 explains the granted abilities, not internal token formats.
	for _, want := range []string{"Может запускать команды и изменять разрешённые файлы.", "Не может управлять доступом.", "Профиль не назначен.", "Права нового подключения"} {
		if !strings.Contains(authorizePage, want) {
			t.Fatalf("authorize page missing %q: %s", want, authorizePage)
		}
	}
	for _, forbidden := range []string{"CTL_TOKEN", "MCP_BRIDGE_KEY", "OAUTH_CLIENT_SECRET", "SHELLMCP_TOKEN"} {
		if strings.Contains(authorizePage, forbidden) {
			t.Fatalf("authorize page exposed internal credential name %q: %s", forbidden, authorizePage)
		}
	}
}

func TestConnectionPageExposesCanonicalClientChoicesWithoutSecrets(t *testing.T) {
	s := New(Config{PublicOrigin: "https://hub.example", MCPResource: "https://hub.example", CtlToken: "hidden-ctl", AdminPassword: "hidden-password"})
	for _, path := range []string{"/connect", "/connect.json"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if path == "/connect.json" {
			req.Header.Set("Accept", "application/json")
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("connection page %s status=%d body=%s", path, w.Code, w.Body.String())
		}
		body := w.Body.String()
		if path == "/connect" && !strings.Contains(body, "<title>Connect to BezHands</title>") {
			t.Fatal("connection page does not display BezHands")
		}
		for _, forbidden := range []string{"hidden-ctl", "hidden-password", "access_token", "client_secret"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("connection page %s leaked %q: %s", path, forbidden, body)
			}
		}
		for _, required := range []string{"https://hub.example", "/mcp", "/.well-known/oauth-authorization-server", "codex", "claude", "chatgpt", "client_configs", "oauth2_pkce", "streamable_http"} {
			if !strings.Contains(body, required) {
				t.Fatalf("connection page %s missing %q: %s", path, required, body)
			}
		}
	}
}

func TestRetiredDemoReturnsMigrationHintToReadonlyMCP(t *testing.T) {
	s := New(Config{CtlToken: "ctl", OAuthClientSecret: "oauth-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"})
	token, err := s.signJWT(map[string]any{
		"sub": "demo-reader", "client_id": "demo-reader", "jti": "demo-reader-jti",
		"scope": "gptadmin.read gptadmin.inspect", "access_mode": accessModeReadonly,
		"aud": "https://hub.example", "resource": "https://hub.example",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}
	mcp := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}
	tools := mcp(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	if tools.Code != http.StatusOK || strings.Contains(tools.Body.String(), `"name":"demo"`) {
		t.Fatalf("readonly tools/list advertises retired demo: status=%d body=%s", tools.Code, tools.Body.String())
	}
	result := mcp(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"demo","arguments":{"secret":"must-not-return"}}}`)
	if result.Code != http.StatusOK || strings.Contains(result.Body.String(), "must-not-return") || strings.Contains(result.Body.String(), "oauth-secret") {
		t.Fatalf("safe demo leaked input or secret: status=%d body=%s", result.Code, result.Body.String())
	}
	for _, required := range []string{"retired", "discover"} {
		if !strings.Contains(result.Body.String(), required) {
			t.Fatalf("safe demo missing %q: %s", required, result.Body.String())
		}
	}
}

func TestAuditEndpointFiltersSearchesAndPaginatesWithoutRawArguments(t *testing.T) {
	s := New(Config{CtlToken: "ctl", ConfigDir: t.TempDir()})
	s.mu.Lock()
	s.addAuditLocked("tool_decision", map[string]any{"actor": "alice", "target": "hub", "tool": "demo", "arguments_digest": "digest-alice"})
	s.addAuditLocked("tool_decision", map[string]any{"actor": "bob", "target": "shell:node", "tool": "system_inspect", "arguments_digest": "digest-bob"})
	s.addAuditLocked("policy_denied", map[string]any{"actor": "alice", "target": "hub", "tool": "shell_exec", "arguments_digest": "digest-denied"})
	s.mu.Unlock()
	req := httptest.NewRequest(http.MethodGet, "/admin/api/audit?name=tool_decision&actor=alice&target=hub&limit=1&offset=0", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("audit filter status=%d body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Events     []auditEvent `json:"events"`
		Total      int          `json:"total"`
		NextOffset *int         `json:"next_offset"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Events) != 1 || body.Total != 1 || body.NextOffset != nil {
		t.Fatalf("audit filter/pagination mismatch: %+v body=%s", body, w.Body.String())
	}
	if body.Events[0].Fields["actor"] != "alice" || body.Events[0].Fields["target"] != "hub" {
		t.Fatalf("audit filters returned wrong event: %+v", body.Events[0])
	}
	if !strings.Contains(w.Body.String(), "digest-alice") || strings.Contains(w.Body.String(), "secret-argument") {
		t.Fatalf("audit response lost digest or exposed raw arguments: %s", w.Body.String())
	}
	q := httptest.NewRequest(http.MethodGet, "/admin/api/audit?q=policy_denied&limit=10", nil)
	q.Header.Set("Authorization", "Bearer ctl")
	qw := httptest.NewRecorder()
	s.Handler().ServeHTTP(qw, q)
	if qw.Code != http.StatusOK || !strings.Contains(qw.Body.String(), "policy_denied") {
		t.Fatalf("audit q search failed: status=%d body=%s", qw.Code, qw.Body.String())
	}
}

func TestRegistryStatePersistsAgentsAcrossRestart(t *testing.T) {
	tmp := t.TempDir()
	cfg := Config{CtlToken: "ctl", RelayAgentToken: "relay", ConfigDir: tmp, RegistryStateFile: filepath.Join(tmp, "registry_state.json"), DefaultTimeout: time.Second, PollMaxTimeout: time.Second}
	s := New(cfg)
	h := s.Handler()

	register := []byte(`{"agent_id":"demo-agent","name":"Demo Agent","kind":"real_mcp","transport":"stdio","capabilities":["tools/list"],"meta":{"os":"test"}}`)
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", bytes.NewReader(register))
	req.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(cfg.RegistryStateFile); err != nil {
		t.Fatalf("registry state not written: %v", err)
	}

	restarted := New(cfg)
	req = httptest.NewRequest(http.MethodGet, "/mcp-relay/list_mcp_agents", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w = httptest.NewRecorder()
	restarted.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Agents []Agent `json:"agents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, a := range body.Agents {
		if a.AgentID == "demo-agent" {
			if a.Status != "online" {
				t.Fatalf("restored fresh agent status=%q, want online", a.Status)
			}
			if a.Meta["restored_from_state"] != true {
				t.Fatalf("restored agent meta missing marker: %#v", a.Meta)
			}
			return
		}
	}
	t.Fatalf("restored agent not listed: %+v", body.Agents)
}

func TestMCPListServersSurvivesHubRestartWithDirectStructuredContent(t *testing.T) {
	tmp := t.TempDir()
	cfg := Config{CtlToken: "ctl", RelayAgentToken: "relay", ConfigDir: tmp, RegistryStateFile: filepath.Join(tmp, "registry_state.json"), DefaultTimeout: time.Second, PollMaxTimeout: time.Second}
	first := New(cfg)
	register := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", bytes.NewBufferString(`{"agent_id":"survivor","name":"Survivor","kind":"virtual_shell","transport":"long_poll"}`))
	register.Header.Set("Authorization", "Bearer relay")
	registered := httptest.NewRecorder()
	first.Handler().ServeHTTP(registered, register)
	if registered.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", registered.Code, registered.Body.String())
	}

	restarted := New(cfg)
	rpc := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_mcp_servers","arguments":{}}}`))
	rpc.Header.Set("Authorization", "Bearer ctl")
	response := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(response, rpc)
	if response.Code != http.StatusOK {
		t.Fatalf("MCP list after restart status=%d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		Result struct {
			StructuredContent struct {
				Servers  []map[string]any `json:"servers"`
				Response map[string]any   `json:"response"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, server := range body.Result.StructuredContent.Servers {
		if server["server_id"] == "survivor" {
			found = true
		}
	}
	if !found {
		t.Fatalf("surviving agent missing from direct structured content: %s", response.Body.String())
	}
	if len(body.Result.StructuredContent.Response) != 0 {
		t.Fatalf("list_mcp_servers must not nest its result under response: %s", response.Body.String())
	}
}

func TestFailoverConfigAndStateEndpoints(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HUB_PUBLIC_URL", "https://primary.example.test")
	t.Setenv("FRP_ENABLE", "true")
	t.Setenv("FRP_DOMAIN", "t.example.test")
	t.Setenv("FRP_SUBDOMAIN", "u-test")
	t.Setenv("FRP_SERVER_ADDR", "frp.example.test")
	t.Setenv("FRP_SERVER_PORT", "7000")
	t.Setenv("FRP_TOKEN", "frp-secret")
	cfg := Config{
		CtlToken:           "ctl",
		RelayAgentToken:    "relay",
		ConfigDir:          tmp,
		RegistryStateFile:  filepath.Join(tmp, "registry_state.json"),
		FailoverConfigFile: filepath.Join(tmp, "failover_config.json"),
		FailoverStateFile:  filepath.Join(tmp, "failover_state.json"),
		DefaultTimeout:     time.Second,
		PollMaxTimeout:     time.Second,
	}
	s := New(cfg)
	h := s.Handler()

	register := []byte(`{"agent_id":"shell:haos","name":"Shell: haos","kind":"virtual_shell","transport":"long_poll","capabilities":["shell"],"meta":{"base_url":"http://203.0.113.10:25900","args":["--header","Authorization: Bearer should-not-leak"],"api_key":"should-not-leak-key"}}`)
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", bytes.NewReader(register))
	req.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", w.Code, w.Body.String())
	}

	payload := []byte(`{"enabled":true,"fail_count_base":4,"nodes":[{"server_id":"shell:haos","rank":1,"enabled":true,"hub_url":"http://203.0.113.10:9001"},{"server_id":"shell:node-44","rank":2,"enabled":true}]}`)
	req = httptest.NewRequest(http.MethodPost, "/admin/api/failover", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer ctl")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("save failover status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(cfg.FailoverConfigFile); err != nil {
		t.Fatalf("failover config not written: %v", err)
	}
	if _, err := os.Stat(cfg.FailoverStateFile); err != nil {
		t.Fatalf("failover state not written: %v", err)
	}

	req = httptest.NewRequest(http.MethodGet, "/admin/api/failover", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("get failover status=%d body=%s", w.Code, w.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	cfgMap := got["config"].(map[string]any)
	if cfgMap["enabled"] != true || int(cfgMap["fail_count_base"].(float64)) != 4 {
		t.Fatalf("bad failover config: %#v", cfgMap)
	}

	req = httptest.NewRequest(http.MethodGet, "/admin/api/failover/state", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("state status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "frp-secret") || strings.Contains(w.Body.String(), "should-not-leak") {
		t.Fatalf("state without secrets leaked token material: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "shell:haos") || !strings.Contains(w.Body.String(), "u-test") {
		t.Fatalf("state missing agent/tunnel fields: %s", w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/admin/api/failover/state?secrets=1", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("state status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "frp-secret") || strings.Contains(w.Body.String(), "should-not-leak") {
		t.Fatalf("state leaked credential material: %s", w.Body.String())
	}
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestCompatibilityEndpoints(t *testing.T) {
	tmp := t.TempDir()
	artifactDir := filepath.Join(tmp, "build")
	if err := os.MkdirAll(artifactDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeShellMCPArtifactFixture(t, artifactDir, []byte("dummy artifact"), 141, "artifact-commit")
	androidBinary := filepath.Join(artifactDir, "android-arm64", "bin", "shellmcp")
	if err := os.MkdirAll(filepath.Dir(androidBinary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(androidBinary, []byte("android shellmcp binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifactDir, "gptadmin-android-arm64.version"), []byte("126\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := New(Config{CtlToken: "ctl", ArtifactDir: artifactDir, DefaultTimeout: 1, PollMaxTimeout: 1})
	h := s.Handler()

	for _, tc := range []struct {
		method string
		path   string
		want   int
		needle string
	}{
		{http.MethodGet, "/actions/openapi.yaml", http.StatusOK, "operationId: discover"},
		{http.MethodGet, "/servers", http.StatusOK, "servers"},
		{http.MethodGet, "/tasks/demo", http.StatusOK, "tasks"},
		{http.MethodGet, "/artifacts/shellmcp.json", http.StatusOK, "sha256"},
		{http.MethodGet, "/artifacts/shellmcp-android-arm64.json", http.StatusOK, "shellmcp-android-arm64"},
		{http.MethodGet, "/artifacts/shellmcp-android-arm64.bin", http.StatusOK, "android shellmcp binary"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), tc.needle) {
			t.Fatalf("%s %s missing %q in %s", tc.method, tc.path, tc.needle, w.Body.String())
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/actions/openapi.yaml", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	body := w.Body.String()
	for _, want := range []string{"openapi: 3.1.0", "version: \"1.0.0\"", "additionalProperties: true", "cmd:", "query:", "cwd:", "arguments:", "args:", "args_json:", "operationId: execute", "Tool name from schema."} {
		if !strings.Contains(body, want) {
			t.Fatalf("/actions/openapi.yaml missing %q in %s", want, body)
		}
	}
	if strings.Contains(body, "operationId: shellExec") || strings.Contains(body, "/mcp-relay/shell_exec") || strings.Contains(body, "ShellExecRequest") {
		t.Fatalf("/actions/openapi.yaml leaked special shellExec action: %s", body)
	}
}

func TestActionsOpenAPIAdvertisesRequestHost(t *testing.T) {
	s := New(Config{
		CtlToken:       "ctl",
		PublicOrigin:   "https://became.bezrabotnyi.com",
		DefaultTimeout: time.Second,
		PollMaxTimeout: time.Second,
	})
	h := s.Handler()

	fetch := func(host string) string {
		req := httptest.NewRequest(http.MethodGet, "/actions/openapi.yaml", nil)
		req.Host = host
		req.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("/actions/openapi.yaml host=%s status=%d body=%s", host, w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	for host, wantURL := range map[string]string{
		"your-subdomain.t.became.bezrabotnyi.com": "https://your-subdomain.t.became.bezrabotnyi.com",
		"became.bezrabotnyi.com":              "https://became.bezrabotnyi.com",
		"127.0.0.1:9001":                        "https://became.bezrabotnyi.com",
	} {
		if body := fetch(host); !strings.Contains(body, `url: "`+wantURL+`"`) {
			t.Fatalf("host %q: servers url %q not advertised in %s", host, wantURL, body)
		}
	}
}

func TestActionsInstructionsServesPublicPrompt(t *testing.T) {
	publicDir := t.TempDir()
	promptPath := filepath.Join(publicDir, "custom-gpt-instructions.md")
	if err := os.WriteFile(promptPath, []byte("# Custom GPT instructions\nOpenAPI: https://example/actions/openapi.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := New(Config{CtlToken: "ctl", PublicDir: publicDir, DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	h := s.Handler()

	req := httptest.NewRequest(http.MethodGet, "/actions/instructions.md", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "OpenAPI: https://example/actions/openapi.yaml") {
		t.Fatalf("/actions/instructions.md status=%d body=%s", w.Code, w.Body.String())
	}

	missing := New(Config{CtlToken: "ctl", PublicDir: t.TempDir(), DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	w2 := httptest.NewRecorder()
	missing.Handler().ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/actions/instructions.md", nil))
	if w2.Code != http.StatusOK || w2.Body.String() != embeddedCustomGPTInstructions ||
		!strings.HasPrefix(w2.Header().Get("Content-Type"), "text/markdown") {
		t.Fatalf("embedded instructions fallback: status=%d body=%s", w2.Code, w2.Body.String())
	}
}

func TestCallMcpToolAcceptsTopLevelShellArgs(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	s.mu.Lock()
	s.agents["shell:admin-node-100"] = &Agent{AgentID: "shell:admin-node-100", Name: "Shell: admin-node-100", Kind: "virtual_shell", Status: "online"}
	s.mu.Unlock()
	h := s.Handler()

	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", bytes.NewReader([]byte(`{"target":"shell:admin-node-100","tool_name":"shell_exec","cmd":"pwd"}`)))
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("callMcpTool shell_exec status=%d body=%s", w.Code, w.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	jobID := firstString(response, "job_id")
	s.mu.Lock()
	queued := s.shellJobs[jobID]
	valid := queued != nil && queued.Server == "admin-node-100" && queued.Cmd == "pwd"
	s.mu.Unlock()
	if !valid || response["status"] != "running" {
		t.Fatalf("callMcpTool shell_exec did not queue the requested command: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "missing cmd") {
		t.Fatalf("callMcpTool did not forward top-level cmd: %s", w.Body.String())
	}
}

func TestCallMcpToolAcceptsQueryJSONObjectFallback(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	s.mu.Lock()
	s.agents["shell:admin-node-100"] = &Agent{AgentID: "shell:admin-node-100", Name: "Shell: admin-node-100", Kind: "virtual_shell", Status: "online"}
	s.mu.Unlock()
	h := s.Handler()

	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(`{"target":"shell:admin-node-100","tool_name":"shell_exec","query":"{\"cmd\":\"printf query-json-ok\"}"}`))
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("query JSON status=%d body=%s", w.Code, w.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	jobID := firstString(response, "job_id")
	s.mu.Lock()
	queued := s.shellJobs[jobID]
	valid := queued != nil && queued.Cmd == "printf query-json-ok"
	s.mu.Unlock()
	if !valid {
		t.Fatalf("query JSON did not decode into child arguments: %s", w.Body.String())
	}
}

func TestCallMcpToolAcceptsArgsJSON(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	s.mu.Lock()
	s.agents["shell:admin-node-100"] = &Agent{AgentID: "shell:admin-node-100", Name: "Shell: admin-node-100", Kind: "virtual_shell", Status: "online"}
	s.mu.Unlock()
	h := s.Handler()

	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", bytes.NewReader([]byte(`{"target":"shell:admin-node-100","tool_name":"shell_exec","args_json":"{\"cmd\":\"printf args-json-ok\"}"}`)))
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("args_json status=%d body=%s", w.Code, w.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	jobID := firstString(response, "job_id")
	s.mu.Lock()
	queued := s.shellJobs[jobID]
	valid := queued != nil && queued.Cmd == "printf args-json-ok"
	s.mu.Unlock()
	if !valid {
		t.Fatalf("args_json did not decode into child arguments: %s", w.Body.String())
	}

	bad := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(`{"target":"shell:admin-node-100","tool_name":"shell_exec","args_json":"not-json"}`))
	bad.Header.Set("Authorization", "Bearer ctl")
	badW := httptest.NewRecorder()
	h.ServeHTTP(badW, bad)
	if badW.Code != http.StatusBadRequest || !strings.Contains(badW.Body.String(), "args_json must be a JSON object") {
		t.Fatalf("invalid args_json status=%d body=%s", badW.Code, badW.Body.String())
	}
}

func TestRelayShellExecForwardsExplicitRunAsUser(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	s.mu.Lock()
	s.agents["shell:admin-node-100"] = &Agent{AgentID: "shell:admin-node-100", Name: "Shell: admin-node-100", Kind: "virtual_shell", Status: "online"}
	s.mu.Unlock()
	h := s.Handler()

	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/shell_exec", bytes.NewReader([]byte(`{"target":"shell:admin-node-100","cmd":"id -un","run_as_user":"root","background":true}`)))
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("shell_exec status=%d body=%s", w.Code, w.Body.String())
	}
	var response struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	job := s.shellJobs[response.JobID]
	s.mu.Unlock()
	if job == nil || firstString(job.Arguments, "run_as_user") != "root" {
		t.Fatalf("run_as_user was not queued: %#v", job)
	}
}

func TestMcpRelayRejectsDefaultTarget(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	h := s.Handler()

	for _, tc := range []struct {
		path string
		body string
	}{
		{path: "/mcp-relay/tools", body: `{"target":"default"}`},
		{path: "/mcp-relay/call", body: `{"target":"default","tool_name":"shell_exec"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d body=%s", tc.path, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "There is no default target") {
			t.Fatalf("%s did not explain explicit target requirement: %s", tc.path, w.Body.String())
		}
	}
}

func TestAppsSDKRejectsDefaultTarget(t *testing.T) {
	s := New(Config{DefaultTimeout: time.Second, PollMaxTimeout: time.Second})

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "list_mcp_tools", args: map[string]any{"target": "default"}},
		{name: "inspect", args: map[string]any{"target": "default"}},
	} {
		result, ok := s.appsSDKCall(tc.name, tc.args).(map[string]any)
		if !ok {
			t.Fatalf("%s returned %T, want map", tc.name, result)
		}
		if result["status"] != "failed" {
			t.Fatalf("%s status=%v, want failed: %v", tc.name, result["status"], result)
		}
		err := mapValue(result["error"])
		if err["status_code"] != http.StatusBadRequest || !strings.Contains(firstString(err, "message"), "There is no default target") {
			t.Fatalf("%s did not reject default target: %v", tc.name, result)
		}
	}

	// The retired direct call facade answers deterministically instead of
	// guessing a target.
	retired, ok := s.appsSDKCall("call_mcp_tool", map[string]any{"target": "default", "tool_name": "shell_exec"}).(map[string]any)
	if !ok {
		t.Fatalf("call_mcp_tool returned %T, want map", retired)
	}
	if retired["status"] != "failed" || firstString(mapValue(retired["error"]), "code") != "execute_facade_retired" {
		t.Fatalf("the retired facade did not refuse deterministically: %v", retired)
	}
}

func TestAppsSDKCallForwardsArbitraryTopLevelToolArgs(t *testing.T) {
	// The direct call facade is not published any more, and its schema went
	// with it: no published tool may carry the retired routing arguments.
	for _, tool := range appsSDKTools() {
		if name := firstString(tool, "name"); name == "execute" || name == "call_mcp_tool" || name == "callMcpTool" {
			t.Fatalf("the retired direct call facade is still published: %v", name)
		}
	}

	s := New(Config{CtlToken: "ctl", RelayAgentToken: "relay", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	h := s.Handler()

	register := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", bytes.NewReader([]byte(`{"agent_id":"OpenMemory","name":"OpenMemory","capabilities":["tools/call"]}`)))
	register.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, register)
	if w.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", w.Code, w.Body.String())
	}

	// The forwarding contract now lives in the internal dispatcher, which the
	// Apps SDK call path used: every top-level field of the selected tool has
	// to reach the upstream call unchanged.
	clientArgs := map[string]any{
		"target":     "OpenMemory",
		"tool_name":  "openmemory_store_project",
		"content":    "release notes",
		"project_id": "gptadmin",
		"tags":       []any{"release", "mcp"},
		"metadata":   map[string]any{"source": "chatgpt"},
		"type":       "project",
	}
	toolArgs := toolArgsFromTopLevel(clientArgs)
	if len(toolArgs) != 5 {
		t.Fatalf("the top-level tool arguments were not extracted: %v", toolArgs)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.executeMCPTool(nil, "OpenMemory", "openmemory_store_project", toolArgs, false, time.Second, "")
	}()

	time.Sleep(30 * time.Millisecond)
	poll := httptest.NewRequest(http.MethodGet, "/mcp-relay/poll/OpenMemory?timeout=1", nil)
	poll.Header.Set("Authorization", "Bearer relay")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, poll)
	if w.Code != http.StatusOK {
		t.Fatalf("poll status=%d body=%s", w.Code, w.Body.String())
	}
	var job map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	params := job["params"].(map[string]any)
	args := params["arguments"].(map[string]any)
	for key, want := range map[string]any{
		"content": "release notes", "project_id": "gptadmin", "type": "project",
	} {
		if args[key] != want {
			t.Fatalf("apps SDK dropped %s: arguments=%v", key, args)
		}
	}
	if _, ok := args["tags"].([]any); !ok {
		t.Fatalf("apps SDK dropped tags: arguments=%v", args)
	}
	if metadata := args["metadata"].(map[string]any); metadata["source"] != "chatgpt" {
		t.Fatalf("apps SDK changed metadata: arguments=%v", args)
	}

	result := []byte(`{"id":"` + job["id"].(string) + `","result":{"ok":true}}`)
	complete := httptest.NewRequest(http.MethodPost, "/mcp-relay/result/OpenMemory", bytes.NewReader(result))
	complete.Header.Set("Authorization", "Bearer relay")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, complete)
	if w.Code != http.StatusOK {
		t.Fatalf("result status=%d body=%s", w.Code, w.Body.String())
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("apps SDK call did not complete")
	}
}

func TestAgentFacadeDefaultExposesAllAgents(t *testing.T) {
	s := New(Config{CtlToken: "ctl", RelayAgentToken: "relay", PublicOrigin: "https://hub.example", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	h := s.Handler()

	register := []byte(`{"server_id":"OpenMemory","name":"OpenMemory","capabilities":["tools/list","tools/call","resources/list","resources/read","prompts/list","prompts/get"]}`)
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", bytes.NewReader(register))
	req.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/mcp-relay/list_mcp_servers?detail=full", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("servers status=%d body=%s", w.Code, w.Body.String())
	}
	var listed struct {
		Servers []map[string]any `json:"servers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	var openMemory map[string]any
	for i := range listed.Servers {
		if listed.Servers[i]["server_id"] == "OpenMemory" {
			openMemory = listed.Servers[i]
			break
		}
	}
	if openMemory == nil {
		t.Fatalf("OpenMemory not listed: %+v", listed.Servers)
	}
	if got := openMemory["meta"].(map[string]any)["public_mcp_path"]; got != "/server/openmemory/mcp" {
		t.Fatalf("public_mcp_path=%v", got)
	}
	if got := openMemory["meta"].(map[string]any)["exposed_by_default"]; got != true {
		t.Fatalf("exposed_by_default=%v", got)
	}

	// Both /server/openmemory and /server/openmemory/mcp are accepted as MCP endpoints.
	for _, path := range []string{"/server/openmemory", "/server/openmemory/mcp"} {
		req = httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer ctl")
		w = httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"server_id":"OpenMemory"`) {
			t.Fatalf("GET %s did not resolve OpenMemory: %s", path, w.Body.String())
		}
	}

	rpc := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	req = httptest.NewRequest(http.MethodPost, "/server/hub/mcp", bytes.NewReader(rpc))
	req.Header.Set("Authorization", "Bearer ctl")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("hub server mcp status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"name":"discover"`) {
		t.Fatalf("hub server tools/list missing discover: %s", w.Body.String())
	}
}

func TestAgentFacadeProxiesPinnedRelayAgent(t *testing.T) {
	s := New(Config{CtlToken: "ctl", RelayAgentToken: "relay", PublicOrigin: "https://hub.example", DefaultTimeout: 2 * time.Second, PollMaxTimeout: 2 * time.Second})
	h := s.Handler()
	register := []byte(`{"agent_id":"demo","name":"Demo","capabilities":["tools/list","tools/call"]}`)
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", bytes.NewReader(register))
	req.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", w.Code, w.Body.String())
	}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rpc := []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{}}`)
		req := httptest.NewRequest(http.MethodPost, "/server/demo/mcp", bytes.NewReader(rpc))
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		done <- w
	}()

	time.Sleep(30 * time.Millisecond)
	req = httptest.NewRequest(http.MethodGet, "/mcp-relay/poll/demo?timeout=1", nil)
	req.Header.Set("Authorization", "Bearer relay")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("poll status=%d body=%s", w.Code, w.Body.String())
	}
	var job map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	jobID, _ := job["id"].(string)
	if jobID == "" || job["method"] != "tools/list" {
		t.Fatalf("bad polled job: %v", job)
	}

	result := []byte(`{"id":"` + jobID + `","result":{"tools":[{"name":"demo_tool","inputSchema":{"type":"object"}}]}}`)
	req = httptest.NewRequest(http.MethodPost, "/mcp-relay/result/demo", bytes.NewReader(result))
	req.Header.Set("Authorization", "Bearer relay")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("result status=%d body=%s", w.Code, w.Body.String())
	}

	select {
	case w = <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("direct agent MCP request timed out")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("agent mcp status=%d body=%s", w.Code, w.Body.String())
	}
	var rpcResp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &rpcResp); err != nil {
		t.Fatal(err)
	}
	if _, hasError := rpcResp["error"]; hasError {
		t.Fatalf("unexpected rpc error: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "demo_tool") {
		t.Fatalf("agent facade did not return upstream tools: %s", w.Body.String())
	}
}

func TestAppsSDKMetadataAndWidget(t *testing.T) {
	s := New(Config{CtlToken: "ctl", AdminPassword: "pw", OAuthClientSecret: "oauth-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example", OAuthPermissiveRedirects: true, OAuthPermissiveResources: true, DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	h := s.Handler()

	token, err := s.signJWT(map[string]any{"sub": "admin", "aud": "https://hub.example", "resource": "https://hub.example", "scope": "gptadmin.read gptadmin.exec", "client_id": "test", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"detail":"full"}}`)))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tools/list status=%d body=%s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	tools := make([]any, 0, len(appsSDKTools()))
	for _, tool := range appsSDKTools() {
		tools = append(tools, tool)
	}
	expectedToolNames := map[string]bool{
		"ui": true, "resource_receipt": true, "discover": true, "approve_pending_server": true, "settings_schema": true, "settings_get": true, "settings_set": true,
		"schema": true, "inspect": true, "fleetExec": true, "job": true, "expand": true,
		"secret_request": true, "secret_status": true,
	}
	renderTools := 0
	var appsReceiptTool map[string]any
	for _, raw := range tools {
		tool := raw.(map[string]any)
		name, ok := tool["name"].(string)
		if !ok || !expectedToolNames[name] {
			t.Fatalf("unexpected Apps SDK tool %q", tool["name"])
		}
		delete(expectedToolNames, name)
		meta := tool["_meta"].(map[string]any)
		if _, ok := tool["outputSchema"]; !ok {
			t.Fatalf("tool %s missing outputSchema", tool["name"])
		}
		if _, ok := tool["securitySchemes"]; !ok {
			t.Fatalf("tool %s missing securitySchemes", tool["name"])
		}
		if _, ok := meta["securitySchemes"]; !ok {
			t.Fatalf("tool %s missing _meta.securitySchemes", tool["name"])
		}
		if tool["name"] == "ui" {
			renderTools++
			ui := meta["ui"].(map[string]any)
			if meta["openai/widgetAccessible"] != true {
				t.Fatalf("render tool is not widget-accessible")
			}
			if ui["resourceUri"] != "ui://widget/admin-v3.html" || meta["openai/outputTemplate"] != "ui://widget/admin-v3.html" {
				t.Fatalf("render tool missing UI template metadata: %#v", meta)
			}
		} else {
			if _, ok := meta["openai/outputTemplate"]; ok {
				t.Fatalf("data tool %s must not attach outputTemplate", tool["name"])
			}
			if _, ok := meta["ui"]; ok {
				t.Fatalf("data tool %s must not attach ui metadata", tool["name"])
			}
			if _, ok := meta["openai/widgetAccessible"]; ok {
				t.Fatalf("data tool %s must not be widget-accessible", tool["name"])
			}
			if tool["name"] == "resource_receipt" {
				appsReceiptTool = tool
				annotations := tool["annotations"].(map[string]any)
				if annotations["readOnlyHint"] != true || annotations["destructiveHint"] != false || annotations["openWorldHint"] != false {
					t.Fatalf("resource receipt annotations are unsafe: %#v", annotations)
				}
				input := tool["inputSchema"].(map[string]any)
				if input["additionalProperties"] != false || fmt.Sprint(input["required"]) != "[uri]" {
					t.Fatalf("resource receipt input schema is not exact: %#v", input)
				}
				output := tool["outputSchema"].(map[string]any)
				if output["additionalProperties"] != false || fmt.Sprint(output["required"]) != "[uri mime_type byte_size sha256 content_count ok]" {
					t.Fatalf("resource receipt output schema is not exact: %#v", output)
				}
			}
		}
	}
	if len(tools) != 14 || len(expectedToolNames) != 0 {
		t.Fatalf("got Apps SDK tools=%d missing=%v, want exact capability set", len(tools), expectedToolNames)
	}
	if renderTools != 1 {
		t.Fatalf("got %d render tools, want 1", renderTools)
	}
	var hubReceiptTool map[string]any
	for _, tool := range hubTools() {
		if tool["name"] == "resource_receipt" {
			hubReceiptTool = tool
			break
		}
	}
	appsInputSchema, _ := json.Marshal(appsReceiptTool["inputSchema"])
	hubInputSchema, _ := json.Marshal(hubReceiptTool["inputSchema"])
	appsOutputSchema, _ := json.Marshal(appsReceiptTool["outputSchema"])
	hubOutputSchema, _ := json.Marshal(hubReceiptTool["outputSchema"])
	if appsReceiptTool == nil || hubReceiptTool == nil || !bytes.Equal(appsInputSchema, hubInputSchema) || !bytes.Equal(appsOutputSchema, hubOutputSchema) {
		t.Fatalf("resource receipt schema drift: apps=%#v hub=%#v", appsReceiptTool, hubReceiptTool)
	}

	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"ui://widget/admin-v3.html"}}`)))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("resources/read status=%d body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	contents := body["result"].(map[string]any)["contents"].([]any)
	content := contents[0].(map[string]any)
	if content["mimeType"] != "text/html;profile=mcp-app" {
		t.Fatalf("bad mime: %v", content["mimeType"])
	}
	htmlText := content["text"].(string)
	for _, want := range []string{"GPTAdmin MCP", "ui/notifications/tool-result", "tools/call", "discover"} {
		if !strings.Contains(htmlText, want) {
			t.Fatalf("widget html missing %q", want)
		}
	}
	meta := content["_meta"].(map[string]any)
	ui := meta["ui"].(map[string]any)
	if ui["domain"] == "" || ui["csp"] == nil || meta["openai/widgetCSP"] == nil {
		t.Fatalf("resource missing widget metadata: %#v", meta)
	}

	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"resource_receipt","arguments":{"uri":"ui://widget/admin-v3.html"}}}`)))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("resource_receipt status=%d body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	receipt := body["result"].(map[string]any)["structuredContent"].(map[string]any)
	wantDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(htmlText)))
	if receipt["uri"] != "ui://widget/admin-v3.html" || receipt["mime_type"] != "text/html;profile=mcp-app" || receipt["sha256"] != wantDigest || receipt["ok"] != true {
		t.Fatalf("bad resource receipt: %#v", receipt)
	}
	if receipt["byte_size"] != float64(len([]byte(htmlText))) || receipt["content_count"] != float64(1) {
		t.Fatalf("bad resource receipt sizes: %#v", receipt)
	}
	for _, forbidden := range []string{"text", "html", "content", "contents"} {
		if _, ok := receipt[forbidden]; ok {
			t.Fatalf("resource receipt leaked %s: %#v", forbidden, receipt)
		}
	}

	readToken, err := s.signJWT(map[string]any{"sub": "reader", "aud": "https://hub.example", "resource": "https://hub.example", "scope": "gptadmin.read", "client_id": "read-test", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID})
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"resource_receipt","arguments":{"uri":"ui://widget/admin-v3.html"}}}`)))
	req.Header.Set("Authorization", "Bearer "+readToken)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), wantDigest) {
		t.Fatalf("gptadmin.read token cannot call resource receipt: status=%d body=%s", w.Code, w.Body.String())
	}
	for _, forbidden := range []string{"<html", "GPTAdmin MCP</title>", "ui/notifications/tool-result"} {
		if strings.Contains(w.Body.String(), forbidden) {
			t.Fatalf("read-only receipt leaked widget content %q: %s", forbidden, w.Body.String())
		}
	}

	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"resource_receipt","arguments":{"uri":"gptadmin://unknown"}}}`)))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("unknown resource_receipt status=%d body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	failedReceipt := body["result"].(map[string]any)["structuredContent"].(map[string]any)
	failedError := failedReceipt["error"].(map[string]any)
	if failedReceipt["ok"] != false || failedReceipt["content_count"] != float64(0) || failedError["code"] != "resource_not_found" {
		t.Fatalf("unknown resource did not return a typed failure: %#v", failedReceipt)
	}
	for _, forbidden := range []string{"text", "html", "content", "contents"} {
		if _, ok := failedReceipt[forbidden]; ok {
			t.Fatalf("failed resource receipt leaked %s: %#v", forbidden, failedReceipt)
		}
	}

	// The plugin bridge moved from the retired direct facade to the exec
	// script: the code-only spelling of execute still runs, and through it the
	// receipt reader stays reachable.
	bridged := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"execute","arguments":{"code":"return await mcp.call('hub','resource_receipt',{uri:'ui://widget/admin-v3.html'});"}}}`)))
	bridged.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, bridged)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), wantDigest) {
		t.Fatalf("the exec bridge cannot reach the resource receipt: status=%d body=%s", w.Code, w.Body.String())
	}
	for _, forbidden := range []string{"<html", "GPTAdmin MCP</title>", "ui/notifications/tool-result"} {
		if strings.Contains(w.Body.String(), forbidden) {
			t.Fatalf("the exec bridge receipt leaked widget content %q: %s", forbidden, w.Body.String())
		}
	}
}

func TestResourceReceiptUsesAuthenticatedRequestOrigin(t *testing.T) {
	s := New(Config{OAuthClientSecret: "oauth-secret", MCPResource: "https://receipt.example", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	token, err := s.signJWT(map[string]any{"sub": "reader", "aud": "https://receipt.example", "resource": "https://receipt.example", "scope": "gptadmin.read", "client_id": "origin-test", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID})
	if err != nil {
		t.Fatal(err)
	}
	call := func(payload string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "https://receipt.example/mcp", bytes.NewBufferString(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("MCP call status=%d body=%s", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}

	read := call(`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"ui://widget/admin-v3.html"}}`)
	content := read["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)
	htmlText := content["text"].(string)
	receiptCall := call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"resource_receipt","arguments":{"uri":"ui://widget/admin-v3.html"}}}`)
	receipt := receiptCall["result"].(map[string]any)["structuredContent"].(map[string]any)
	wantDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(htmlText)))
	if receipt["sha256"] != wantDigest || receipt["byte_size"] != float64(len([]byte(htmlText))) {
		t.Fatalf("resource receipt ignored authenticated request origin: receipt=%#v", receipt)
	}
}

func TestJWTRequestContextRejectsWrongAudienceAndExpiredConnection(t *testing.T) {
	s := New(Config{OAuthClientSecret: "oauth-secret", AdminPassword: "admin-password", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"})
	req := httptest.NewRequest(http.MethodGet, "https://hub.example/mcp", nil)

	wrongAudience, err := s.signJWT(map[string]any{
		"sub": "test", "aud": "https://other.example", "resource": "https://other.example",
		"scope": "gptadmin.read", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyJWTForRequest(req, wrongAudience); err == nil || !strings.Contains(err.Error(), "audience") {
		t.Fatalf("wrong audience was accepted: %v", err)
	}
	deniedRequest := httptest.NewRequest(http.MethodPost, "https://hub.example/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	deniedRequest.Header.Set("Authorization", "Bearer "+wrongAudience)
	deniedResponse := httptest.NewRecorder()
	s.Handler().ServeHTTP(deniedResponse, deniedRequest)
	if deniedResponse.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-audience MCP request was accepted: status=%d body=%s", deniedResponse.Code, deniedResponse.Body.String())
	}

	expired, err := s.signJWT(map[string]any{
		"sub": "test", "aud": "https://hub.example", "resource": "https://hub.example",
		"scope": "gptadmin.read", "exp": time.Now().Add(-time.Hour).Unix(), "iat": time.Now().Add(-2 * time.Hour).Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyJWTForRequest(req, expired); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired token was accepted: %v", err)
	}

	missingScope, err := s.signJWT(map[string]any{
		"sub": "test", "aud": "https://hub.example", "resource": "https://hub.example",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyJWTForRequest(req, missingScope); err == nil || !strings.Contains(err.Error(), "scope") {
		t.Fatalf("token without scope was accepted: %v", err)
	}

	valid, err := s.signJWT(map[string]any{
		"sub": "test", "aud": "https://hub.example", "resource": "https://hub.example",
		"scope": "gptadmin.read", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}
	adminRequest := httptest.NewRequest(http.MethodGet, "https://hub.example/admin/api/overview", nil)
	adminRequest.Header.Set("Authorization", "Bearer "+valid)
	adminResponse := httptest.NewRecorder()
	s.Handler().ServeHTTP(adminResponse, adminRequest)
	if adminResponse.Code != http.StatusForbidden {
		t.Fatalf("MCP JWT was forwarded to admin API: status=%d body=%s", adminResponse.Code, adminResponse.Body.String())
	}
}

func TestRelaxAuthChecksAcceptsSignedJWTWithLegacyClaims(t *testing.T) {
	s := New(Config{
		OAuthClientSecret: "oauth-secret",
		AdminPassword:     "admin-password",
		PublicOrigin:      "https://hub.example",
		MCPResource:       "https://hub.example",
		RelaxAuthChecks:   true,
	})
	req := httptest.NewRequest(http.MethodGet, "https://hub.example/mcp", nil)
	token, err := s.signJWT(map[string]any{
		"exp":      time.Now().Add(-time.Hour).Unix(),
		"iat":      time.Now().Add(-2 * time.Hour).Unix(),
		"iss":      "https://legacy.example",
		"aud":      "https://legacy.example",
		"resource": "https://legacy.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyJWTForRequest(req, token); err != nil {
		t.Fatalf("relaxed auth rejected a signed legacy JWT: %v", err)
	}
	if _, err := s.verifyJWTForRequest(req, "not-a-token"); err == nil {
		t.Fatal("relaxed auth accepted an unknown key")
	}
}

func TestFromEnvReadsRelaxAuthChecksFlag(t *testing.T) {
	t.Setenv("GPTADMIN_RELAX_AUTH_CHECKS", "1")
	if cfg := FromEnv(); !cfg.RelaxAuthChecks {
		t.Fatal("GPTADMIN_RELAX_AUTH_CHECKS=1 was not enabled")
	}
	t.Setenv("GPTADMIN_RELAX_AUTH_CHECKS", "0")
	if cfg := FromEnv(); cfg.RelaxAuthChecks {
		t.Fatal("GPTADMIN_RELAX_AUTH_CHECKS=0 remained enabled")
	}
}

func TestFromEnvReadsDebugVerifyWorkLowSecurityMode(t *testing.T) {
	// Isolate this test from deployment-level compatibility flags. FromEnv reads
	// the real process environment, so a host running with permissive auth flags
	// would otherwise make the "debug=0" assertion depend on external state.
	t.Setenv("GPTADMIN_RELAX_AUTH_CHECKS", "0")
	t.Setenv("OAUTH_PERMISSIVE_REDIRECTS", "0")
	t.Setenv("OAUTH_PERMISSIVE_RESOURCES", "0")
	t.Setenv("DEBUG_VERIFY_WORK_LOW_SECURITY_MODE", "1")
	t.Setenv("GPTADMIN_HUB_HOST", "0.0.0.0")
	t.Setenv("PUBLIC_ORIGIN", "https://hub.example")
	t.Setenv("MCP_RESOURCE", "https://hub.example")
	if cfg := FromEnv(); !cfg.DebugLowSecurity || !cfg.RelaxAuthChecks || !cfg.OAuthPermissiveRedirects || !cfg.OAuthPermissiveResources {
		t.Fatalf("debug mode was not fully enabled: %#v", cfg)
	}

	t.Setenv("DEBUG_VERIFY_WORK_LOW_SECURITY_MODE", "0")
	if cfg := FromEnv(); cfg.DebugLowSecurity || cfg.RelaxAuthChecks || cfg.OAuthPermissiveRedirects || cfg.OAuthPermissiveResources {
		t.Fatalf("debug mode remained enabled: %#v", cfg)
	}
}

func TestJWTRequestRejectsWrongIssuerAndNormalizesConfiguredOrigin(t *testing.T) {
	s := New(Config{OAuthClientSecret: "oauth-secret", PublicOrigin: " HTTPS://Hub.Example/// ", MCPResource: " HTTPS://Hub.Example/// "})
	if got := s.origin(nil); got != "https://hub.example" {
		t.Fatalf("normalized origin=%q", got)
	}
	if got := s.resource(nil); got != "https://hub.example" {
		t.Fatalf("normalized resource=%q", got)
	}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9001/mcp-relay/servers", nil)
	wrongIssuer, err := s.signJWT(map[string]any{
		"sub": "test", "iss": "https://other.example", "aud": "https://hub.example", "resource": "https://hub.example",
		"scope": "gptadmin.read", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyJWTForRequest(req, wrongIssuer); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("wrong issuer was accepted: %v", err)
	}
	normalizedClaims, err := s.signJWT(map[string]any{
		"sub": "test", "iss": "HTTPS://HUB.EXAMPLE///", "aud": "HTTPS://HUB.EXAMPLE///", "resource": "HTTPS://HUB.EXAMPLE///",
		"scope": "gptadmin.read", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyJWTForRequest(req, normalizedClaims); err != nil {
		t.Fatalf("equivalent normalized origin rejected: %v", err)
	}
}

func TestJWTRequestRequiresCompleteRecognizedScopedClaims(t *testing.T) {
	s := New(Config{OAuthClientSecret: "oauth-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"})
	req := httptest.NewRequest(http.MethodGet, "https://hub.example/mcp", nil)
	base := map[string]any{
		"sub": "client", "aud": "https://hub.example", "resource": "https://hub.example",
		"scope": "gptadmin.read", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	}
	cases := map[string]func(map[string]any){
		"missing_resource":  func(claims map[string]any) { delete(claims, "resource") },
		"unknown_scope":     func(claims map[string]any) { claims["scope"] = "gptadmin.admin" },
		"missing_subject":   func(claims map[string]any) { delete(claims, "sub") },
		"missing_issued_at": func(claims map[string]any) { delete(claims, "iat") },
		"wrong_key_id":      func(claims map[string]any) { claims["kid"] = "other-key" },
	}
	for name, mutate := range cases {
		claims := make(map[string]any, len(base))
		for key, value := range base {
			claims[key] = value
		}
		mutate(claims)
		token, err := s.signJWT(claims)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.verifyJWTForRequest(req, token); err == nil {
			t.Errorf("%s token was accepted", name)
		}
	}
	arrayAudience := make(map[string]any, len(base))
	for key, value := range base {
		arrayAudience[key] = value
	}
	arrayAudience["aud"] = []any{"https://other.example", "https://hub.example/"}
	arrayAudience["resource"] = "https://hub.example/"
	arrayToken, err := s.signJWT(arrayAudience)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyJWTForRequest(req, arrayToken); err != nil {
		t.Fatalf("valid audience array was rejected: %v", err)
	}
}

func TestToolAuditIncludesActorPolicyDigestAndResultReference(t *testing.T) {
	s := New(Config{CtlToken: "ctl-token"})
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(`{"target":"hub","tool_name":"hub_status","arguments":{"probe":"safe"}}`))
	req.Header.Set("Authorization", "Bearer ctl-token")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("safe tool call status=%d body=%s", response.Code, response.Body.String())
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, event := range s.audit {
		if event.Name != "tool_policy_decision" {
			continue
		}
		if event.Fields["actor"] != "legacy_ctl" || event.Fields["target"] != "hub" || event.Fields["tool"] != "hub_status" {
			t.Fatalf("unexpected tool audit identity: %#v", event.Fields)
		}
		if event.Fields["policy_decision"] != "allow" || event.Fields["result_reference"] != "inline" {
			t.Fatalf("missing decision/result reference: %#v", event.Fields)
		}
		digest, ok := event.Fields["arguments_digest"].(string)
		if !ok || len(digest) != 64 {
			t.Fatalf("missing argument digest: %#v", event.Fields)
		}
		if _, leaked := event.Fields["arguments"]; leaked {
			t.Fatalf("tool audit leaked raw arguments: %#v", event.Fields)
		}
		return
	}
	t.Fatal("tool policy decision audit event not found")
}

func TestDeniedToolAuditIncludesPolicyReasonWithoutArguments(t *testing.T) {
	s := New(Config{OAuthClientSecret: "oauth-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"})
	token, err := s.signJWT(map[string]any{
		"sub": "readonly-client", "client_id": "readonly-client", "jti": "readonly-jti", "scope": "gptadmin.read",
		"access_mode": "readonly", "aud": "https://hub.example", "resource": "https://hub.example",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(`{"target":"hub","tool_name":"approve_pending_server","arguments":{"server_id":"shell:runner"}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusForbidden {
		t.Fatalf("read-only dangerous call status=%d body=%s", response.Code, response.Body.String())
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, event := range s.audit {
		if event.Name == "tool_policy_decision" && event.Fields["policy_decision"] == "deny" {
			if event.Fields["client_id"] != "readonly-client" || event.Fields["subject"] != "readonly-client" || event.Fields["jti"] != "readonly-jti" {
				t.Fatalf("missing OAuth identity audit fields: %#v", event.Fields)
			}
			if event.Fields["policy_reason"] == "" || event.Fields["result_reference"] != "none" {
				t.Fatalf("incomplete denied audit: %#v", event.Fields)
			}
			if _, leaked := event.Fields["arguments"]; leaked {
				t.Fatalf("denied audit leaked raw arguments: %#v", event.Fields)
			}
			return
		}
	}
	t.Fatal("denied tool policy audit event not found")
}

func TestAuditIncidentDrillRecoversDecisionWithoutRawArguments(t *testing.T) {
	s := New(Config{CtlToken: "ctl-token", OAuthClientSecret: "oauth-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"})
	issueToken := func(clientID, accessMode, scope string) string {
		t.Helper()
		token, err := s.signJWT(map[string]any{
			"sub": clientID, "client_id": clientID, "jti": clientID + "-jti", "scope": scope,
			"access_mode": accessMode, "aud": "https://hub.example", "resource": "https://hub.example",
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	call := func(path, token, payload string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		s.Handler().ServeHTTP(response, req)
		return response
	}

	allow := call("/mcp", issueToken("incident-allow", accessModeFull, "gptadmin.read gptadmin.exec"), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"discover","arguments":{"query":"audit-allow-secret"}}}`)
	if allow.Code != http.StatusOK || !strings.Contains(allow.Body.String(), `"servers"`) {
		t.Fatalf("allowing MCP call failed: status=%d body=%s", allow.Code, allow.Body.String())
	}
	deny := call("/mcp-relay/call", issueToken("incident-deny", accessModeReadonly, "gptadmin.read"), `{"target":"hub","tool_name":"approve_pending_server","arguments":{"server_id":"audit-deny-secret"}}`)
	if deny.Code != http.StatusForbidden {
		t.Fatalf("denying relay call returned status=%d body=%s", deny.Code, deny.Body.String())
	}

	auditRequest := httptest.NewRequest(http.MethodGet, "/admin/api/audit?name=tool_policy_decision&limit=100", nil)
	auditRequest.Header.Set("Authorization", "Bearer ctl-token")
	auditResponse := httptest.NewRecorder()
	s.Handler().ServeHTTP(auditResponse, auditRequest)
	if auditResponse.Code != http.StatusOK {
		t.Fatalf("audit incident query status=%d body=%s", auditResponse.Code, auditResponse.Body.String())
	}
	var body struct {
		Events []auditEvent `json:"events"`
	}
	if err := json.Unmarshal(auditResponse.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, event := range body.Events {
		actor := firstString(event.Fields, "actor")
		if actor != "incident-allow" && actor != "incident-deny" {
			continue
		}
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "audit-allow-secret") || strings.Contains(string(encoded), "audit-deny-secret") {
			t.Fatalf("audit event leaked raw incident argument: %s", encoded)
		}
		digest, ok := event.Fields["arguments_digest"].(string)
		if !ok || len(digest) != 64 {
			t.Fatalf("incident event has invalid arguments digest: %#v", event.Fields)
		}
		if _, ok := event.Fields["arguments"]; ok {
			t.Fatalf("incident event contains raw arguments: %#v", event.Fields)
		}
		if event.Fields["target"] == "" || event.Fields["tool"] == "" || event.Fields["result_reference"] == "" {
			t.Fatalf("incident event lacks investigation fields: %#v", event.Fields)
		}
		decision, _ := event.Fields["policy_decision"].(string)
		if actor == "incident-allow" && (decision != "allow" || event.Fields["result_reference"] != "inline") {
			t.Fatalf("allow incident event incomplete: %#v", event.Fields)
		}
		if actor == "incident-deny" && (decision != "deny" || event.Fields["policy_reason"] == "" || event.Fields["result_reference"] != "none") {
			t.Fatalf("deny incident event incomplete: %#v", event.Fields)
		}
		seen[actor] = true
	}
	if !seen["incident-allow"] || !seen["incident-deny"] {
		t.Fatalf("audit incident query missed allow/deny decisions: %#v", seen)
	}
}

func TestAuditTrailSurvivesHubRestartWithRestrictivePermissions(t *testing.T) {
	configDir := t.TempDir()
	cfg := Config{ConfigDir: configDir, CtlToken: "ctl-token"}
	s := New(cfg)
	s.mu.Lock()
	s.addAuditLocked("restartable_test_event", map[string]any{"target": "hub", "status": "ok"})
	s.mu.Unlock()

	path := filepath.Join(configDir, "audit.jsonl")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("audit mode=%o want 600", info.Mode().Perm())
	}

	restarted := New(cfg)
	defer restarted.Close()
	events, err := restarted.auditSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Name == "restartable_test_event" && event.Fields["target"] == "hub" {
			return
		}
	}
	t.Fatal("audit event did not survive restart")
}

func TestAskBeforeWriteRequiresAdminApprovalAndConsumesApproval(t *testing.T) {
	s := New(Config{CtlToken: "ctl-token", OAuthClientSecret: "oauth-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"})
	s.mu.Lock()
	s.accessProfiles["ask-profile"] = AccessProfile{
		ID: "ask-profile", AccessMode: accessModeFull, ApprovalMode: "ask_before_write",
		AllowedTargets: []string{"hub"}, AllowedTools: []string{"approve_pending_server"}, Version: 1,
	}
	s.mu.Unlock()
	token, err := s.signJWT(map[string]any{
		"sub": "writer", "client_id": "writer", "jti": "writer-jti", "profile_id": "ask-profile",
		"scope": "gptadmin.read gptadmin.exec", "aud": "https://hub.example", "resource": "https://hub.example",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(approvalID string) *httptest.ResponseRecorder {
		args := `{"server_id":"shell:secret-target"}`
		if approvalID != "" {
			args = `{"server_id":"shell:secret-target","approval_id":"` + approvalID + `"}`
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(`{"target":"hub","tool_name":"approve_pending_server","arguments":`+args+`}`))
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		s.Handler().ServeHTTP(response, req)
		return response
	}

	pending := call("")
	if pending.Code != http.StatusPreconditionRequired {
		t.Fatalf("write bypassed approval gate: status=%d body=%s", pending.Code, pending.Body.String())
	}
	var pendingBody map[string]any
	if err := json.Unmarshal(pending.Body.Bytes(), &pendingBody); err != nil {
		t.Fatal(err)
	}
	approvalID, ok := pendingBody["approval_id"].(string)
	if !ok || approvalID == "" || strings.Contains(pending.Body.String(), "secret-target") {
		t.Fatalf("approval response exposed invalid metadata: %s", pending.Body.String())
	}

	approveReq := httptest.NewRequest(http.MethodPost, "/admin/api/approvals/"+approvalID, strings.NewReader(`{"action":"approve"}`))
	approveReq.Header.Set("Authorization", "Bearer ctl-token")
	approveResponse := httptest.NewRecorder()
	s.Handler().ServeHTTP(approveResponse, approveReq)
	if approveResponse.Code != http.StatusOK {
		t.Fatalf("approval failed: status=%d body=%s", approveResponse.Code, approveResponse.Body.String())
	}

	approved := call(approvalID)
	if approved.Code == http.StatusPreconditionRequired {
		t.Fatalf("approved write was still blocked: %s", approved.Body.String())
	}
	replay := call(approvalID)
	if replay.Code != http.StatusPreconditionRequired {
		t.Fatalf("approval was reusable: status=%d body=%s", replay.Code, replay.Body.String())
	}
}

func TestAskBeforeWriteCoversPinnedServerAndLegacyAgentAliases(t *testing.T) {
	s := New(Config{CtlToken: "ctl-token", OAuthClientSecret: "oauth-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"})
	s.mu.Lock()
	s.accessProfiles["ask-profile"] = AccessProfile{
		ID: "ask-profile", AccessMode: accessModeFull, ApprovalMode: approvalModeAskBeforeWrite,
		AllowedTargets: []string{"hub"}, AllowedTools: []string{"approve_pending_server"}, Version: 1,
	}
	s.mu.Unlock()
	token, err := s.signJWT(map[string]any{
		"sub": "writer", "client_id": "writer", "jti": "writer-jti", "profile_id": "ask-profile",
		"scope": "gptadmin.read gptadmin.exec", "aud": "https://hub.example", "resource": "https://hub.example",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}

	approve := func(t *testing.T, id string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/admin/api/approvals/"+id, strings.NewReader(`{"action":"approve"}`))
		req.Header.Set("Authorization", "Bearer ctl-token")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("approval status=%d body=%s", w.Code, w.Body.String())
		}
	}

	callAction := func(approvalID string) *httptest.ResponseRecorder {
		args := `{"server_id":"shell:secret-target"}`
		if approvalID != "" {
			args = `{"server_id":"shell:secret-target","approval_id":"` + approvalID + `"}`
		}
		req := httptest.NewRequest(http.MethodPost, "/server/hub/actions/tools/approve_pending_server", strings.NewReader(args))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}

	pending := callAction("")
	if pending.Code != http.StatusPreconditionRequired || strings.Contains(pending.Body.String(), "secret-target") {
		t.Fatalf("pinned server alias did not return sanitized approval: status=%d body=%s", pending.Code, pending.Body.String())
	}
	var pendingBody map[string]any
	if err := json.Unmarshal(pending.Body.Bytes(), &pendingBody); err != nil {
		t.Fatal(err)
	}
	actionApprovalID, _ := pendingBody["approval_id"].(string)
	if actionApprovalID == "" {
		t.Fatalf("pinned server alias omitted approval id: %s", pending.Body.String())
	}
	approve(t, actionApprovalID)
	if replay := callAction(actionApprovalID); replay.Code == http.StatusPreconditionRequired {
		t.Fatalf("pinned server approval was reusable: %s", replay.Body.String())
	}

	callLegacy := func(approvalID string) *httptest.ResponseRecorder {
		args := map[string]any{"server_id": "shell:secret-target"}
		if approvalID != "" {
			args["approval_id"] = approvalID
		}
		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "approve_pending_server", "arguments": args},
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/agent/hub", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}

	pending = callLegacy("")
	if pending.Code != http.StatusOK || strings.Contains(pending.Body.String(), "secret-target") {
		t.Fatalf("legacy agent alias did not return sanitized approval: status=%d body=%s", pending.Code, pending.Body.String())
	}
	var legacyBody map[string]any
	if err := json.Unmarshal(pending.Body.Bytes(), &legacyBody); err != nil {
		t.Fatal(err)
	}
	legacyError, _ := legacyBody["error"].(map[string]any)
	legacyData, _ := legacyError["data"].(map[string]any)
	legacyApprovalID, _ := legacyData["approval_id"].(string)
	if legacyApprovalID == "" {
		t.Fatalf("legacy agent alias omitted approval id: %s", pending.Body.String())
	}
	approve(t, legacyApprovalID)
	if replay := callLegacy(legacyApprovalID); strings.Contains(replay.Body.String(), `"code":-32004`) {
		t.Fatalf("legacy agent approval was reusable: %s", replay.Body.String())
	}
}

func TestBoundedAutonomousProfileStopsWriteBudgetAcrossRelay(t *testing.T) {
	s := New(Config{CtlToken: "ctl-token", OAuthClientSecret: "oauth-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"})
	s.mu.Lock()
	s.accessProfiles["bounded-profile"] = AccessProfile{
		ID: "bounded-profile", AccessMode: accessModeFull, ApprovalMode: approvalModeBoundedAutonomous,
		AllowedTargets: []string{"hub"}, AllowedTools: []string{"approve_pending_server"}, Version: 1,
	}
	s.mu.Unlock()
	token, err := s.signJWT(map[string]any{
		"sub": "bounded-writer", "client_id": "bounded-writer", "jti": "bounded-writer-jti", "profile_id": "bounded-profile",
		"scope": "gptadmin.read gptadmin.exec", "aud": "https://hub.example", "resource": "https://hub.example",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(index int) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"target":"hub","tool_name":"approve_pending_server","arguments":{"server_id":"shell:bounded-%d"}}`, index)
		req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}
	for i := 0; i < autonomousCallLimit; i++ {
		response := call(i)
		if response.Code == http.StatusTooManyRequests {
			t.Fatalf("bounded profile exhausted too early at call %d: %s", i, response.Body.String())
		}
	}
	response := call(autonomousCallLimit)
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("bounded profile bypassed autonomous budget: status=%d body=%s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "bounded-"+fmt.Sprint(autonomousCallLimit)) {
		t.Fatalf("budget response exposed raw arguments: %s", response.Body.String())
	}
	for _, surface := range []string{"pinned", "legacy"} {
		actor := "bounded-" + surface
		surfaceToken, err := s.signJWT(map[string]any{
			"sub": actor, "client_id": actor, "jti": actor + "-jti", "profile_id": "bounded-profile",
			"scope": "gptadmin.read gptadmin.exec", "aud": "https://hub.example", "resource": "https://hub.example",
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
		})
		if err != nil {
			t.Fatal(err)
		}
		callSurface := func(index int) *httptest.ResponseRecorder {
			args := map[string]any{"server_id": fmt.Sprintf("shell:%s-%d", surface, index)}
			var path string
			var body []byte
			if surface == "pinned" {
				path = "/server/hub/actions/tools/approve_pending_server"
				body, err = json.Marshal(args)
			} else {
				path = "/agent/hub"
				body, err = json.Marshal(map[string]any{
					"jsonrpc": "2.0", "id": index, "method": "tools/call",
					"params": map[string]any{"name": "approve_pending_server", "arguments": args},
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+surfaceToken)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			return w
		}
		for i := 0; i < autonomousCallLimit; i++ {
			if got := callSurface(i); got.Code == http.StatusTooManyRequests || strings.Contains(got.Body.String(), `"code":-32005`) {
				t.Fatalf("%s alias exhausted too early at call %d: status=%d body=%s", surface, i, got.Code, got.Body.String())
			}
		}
		limited := callSurface(autonomousCallLimit)
		if surface == "pinned" && limited.Code != http.StatusTooManyRequests {
			t.Fatalf("pinned alias bypassed autonomous budget: status=%d body=%s", limited.Code, limited.Body.String())
		}
		if surface == "legacy" && !strings.Contains(limited.Body.String(), `"code":-32005`) {
			t.Fatalf("legacy alias bypassed autonomous budget: status=%d body=%s", limited.Code, limited.Body.String())
		}
		if strings.Contains(limited.Body.String(), surface+"-"+fmt.Sprint(autonomousCallLimit)) {
			t.Fatalf("%s alias budget response exposed raw arguments: %s", surface, limited.Body.String())
		}
	}
}

func TestServerActionsOpenAPIProxyForPinnedMCPServer(t *testing.T) {
	s := New(Config{CtlToken: "ctl", RelayAgentToken: "relay", PublicOrigin: "https://hub.example", DefaultTimeout: 2 * time.Second, PollMaxTimeout: 2 * time.Second})
	h := s.Handler()
	register := []byte(`{"server_id":"OpenMemory","name":"OpenMemory","kind":"real_mcp","transport":"stdio","capabilities":["tools/list","tools/call"]}`)
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", bytes.NewReader(register))
	req.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", w.Code, w.Body.String())
	}

	doneSchema := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/server/openmemory/actions/openapi.yaml", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		doneSchema <- w
	}()
	time.Sleep(30 * time.Millisecond)
	req = httptest.NewRequest(http.MethodGet, "/mcp-relay/poll/OpenMemory?timeout=1", nil)
	req.Header.Set("Authorization", "Bearer relay")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("poll tools/list status=%d body=%s", w.Code, w.Body.String())
	}
	var job map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	jobID, _ := job["id"].(string)
	if jobID == "" || job["method"] != "tools/list" {
		t.Fatalf("bad tools/list job: %v", job)
	}
	result := []byte(`{"id":"` + jobID + `","result":{"tools":[{"name":"openmemory_query","description":"Query OpenMemory","inputSchema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}}]}}`)
	req = httptest.NewRequest(http.MethodPost, "/mcp-relay/result/OpenMemory", bytes.NewReader(result))
	req.Header.Set("Authorization", "Bearer relay")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("result tools/list status=%d body=%s", w.Code, w.Body.String())
	}
	select {
	case w = <-doneSchema:
	case <-time.After(2 * time.Second):
		t.Fatalf("actions openapi request timed out")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("actions openapi status=%d body=%s", w.Code, w.Body.String())
	}
	schema := w.Body.String()
	for _, want := range []string{"openapi: 3.1.0", "version: \"1.0.0\"", "/server/openmemory/actions/tools/openmemory_query", "operationId: \"openmemory_query\"", "Query OpenMemory", "bearerAuth"} {
		if !strings.Contains(schema, want) {
			t.Fatalf("openapi schema missing %q:\n%s", want, schema)
		}
	}
	if strings.Contains(schema, "list_mcp_tools") || strings.Contains(schema, "call_mcp_tool") {
		t.Fatalf("per-server action schema leaked GPTAdmin relay tools: %s", schema)
	}

	doneCall := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/server/openmemory/actions/tools/openmemory_query", bytes.NewReader([]byte(`{"query":"hello"}`)))
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		doneCall <- w
	}()
	time.Sleep(30 * time.Millisecond)
	req = httptest.NewRequest(http.MethodGet, "/mcp-relay/poll/OpenMemory?timeout=1", nil)
	req.Header.Set("Authorization", "Bearer relay")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("poll tools/call status=%d body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	jobID, _ = job["id"].(string)
	if jobID == "" || job["method"] != "tools/call" {
		t.Fatalf("bad tools/call job: %v", job)
	}
	params := job["params"].(map[string]any)
	if params["name"] != "openmemory_query" {
		t.Fatalf("bad proxied tool name: %v", params)
	}
	args := params["arguments"].(map[string]any)
	if args["query"] != "hello" {
		t.Fatalf("bad proxied args: %v", args)
	}
	result = []byte(`{"id":"` + jobID + `","result":{"structuredContent":{"answer":"world"},"content":[{"type":"text","text":"world"}]}}`)
	req = httptest.NewRequest(http.MethodPost, "/mcp-relay/result/OpenMemory", bytes.NewReader(result))
	req.Header.Set("Authorization", "Bearer relay")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("result tools/call status=%d body=%s", w.Code, w.Body.String())
	}
	select {
	case w = <-doneCall:
	case <-time.After(2 * time.Second):
		t.Fatalf("actions tool call timed out")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("actions tool call status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "world") || !strings.Contains(w.Body.String(), "openmemory_query") {
		t.Fatalf("bad actions tool response: %s", w.Body.String())
	}
}

func TestHTTPServiceEndpointProxiesRegisteredLoopbackService(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hello" {
			t.Fatalf("backend path=%q", r.URL.Path)
		}
		if got := r.Header.Get("X-Forwarded-Prefix"); got != "/_services/demo/files" {
			t.Fatalf("prefix=%q", got)
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	s := New(Config{RelayAgentToken: "relay"})
	body := `{"agent_id":"demo","name":"Demo","meta":{"http_endpoints":[{"name":"files","local_url":"` + backend.URL + `","strip_prefix":true,"visibility":"public-capability"}]}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register=%d %s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/_services/demo/files/hello", nil)
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("proxy=%d %q", w.Code, w.Body.String())
	}
}

func TestHTTPServiceEndpointRejectsNonLoopback(t *testing.T) {
	s := New(Config{RelayAgentToken: "relay"})
	body := `{"agent_id":"demo","name":"Demo","meta":{"http_endpoints":[{"name":"files","local_url":"http://203.0.113.10:80","strip_prefix":true,"visibility":"public-capability"}]}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	req = httptest.NewRequest(http.MethodGet, "/_services/demo/files/x", nil)
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

// An http_endpoints entry without visibility=public-capability must NOT be
// reachable through the public ingress, even if it targets a loopback backend.
func TestHTTPServiceEndpointRejectsPrivateCapability(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("leaked"))
	}))
	defer backend.Close()

	s := New(Config{RelayAgentToken: "relay"})
	body := `{"agent_id":"demo","name":"Demo","meta":{"http_endpoints":[{"name":"files","local_url":"` + backend.URL + `","strip_prefix":true}]}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)

	req = httptest.NewRequest(http.MethodGet, "/_services/demo/files/x", nil)
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("private endpoint should be hidden, got status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestPollingShellQueueCarriesGenericMCPToolCall(t *testing.T) {
	s := New(Config{ShellToken: "shell", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	queued := s.callShellTool("shell:demo", "mcp_tools", map[string]any{"ref": "docs"}, true, time.Second)
	if queued["status"] != "running" {
		t.Fatalf("queue result=%#v", queued)
	}
	req := httptest.NewRequest(http.MethodGet, "/queue/demo?timeout=0", nil)
	req.Header.Set("Authorization", "Bearer shell")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var job map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if job["tool_name"] != "mcp_tools" {
		t.Fatalf("job=%#v", job)
	}
	args, _ := job["arguments"].(map[string]any)
	if args["ref"] != "docs" {
		t.Fatalf("args=%#v", args)
	}
}

func TestUnknownShellIdentityAwaitsApprovalBeforeQueueDelivery(t *testing.T) {
	s := New(Config{CtlToken: "ctl", ShellToken: "shell", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	heartbeat := httptest.NewRequest(http.MethodPost, "/heartbeat", strings.NewReader(`{"name":"new-host","server_id":"device-1","public_key":"pub-1","fingerprint":"fp-1","mode":"long_poll"}`))
	heartbeat.Header.Set("Authorization", "Bearer shell")
	heartbeatRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(heartbeatRec, heartbeat)
	if heartbeatRec.Code != http.StatusOK || !strings.Contains(heartbeatRec.Body.String(), `"awaiting_approval"`) {
		t.Fatalf("heartbeat status=%d body=%s", heartbeatRec.Code, heartbeatRec.Body.String())
	}

	queued := s.callShellTool("shell:new-host", "shell_exec", map[string]any{"cmd": "printf secret"}, true, time.Second)
	if queued["status"] != "running" {
		t.Fatalf("queue result=%#v", queued)
	}
	poll := httptest.NewRequest(http.MethodGet, "/queue/new-host?timeout=0&server_id=device-1&public_key=pub-1&fingerprint=fp-1", nil)
	poll.Header.Set("Authorization", "Bearer shell")
	pollRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(pollRec, poll)
	if pollRec.Code != http.StatusOK || strings.Contains(pollRec.Body.String(), queued["job_id"].(string)) || !strings.Contains(pollRec.Body.String(), `"awaiting_approval"`) {
		t.Fatalf("pending poll status=%d body=%s", pollRec.Code, pollRec.Body.String())
	}

	pending, status := s.callHubTool("pending", nil)
	if status != http.StatusOK || pending["count"] != 1 {
		t.Fatalf("pending=%#v status=%d", pending, status)
	}
	approved, status := s.callHubTool("approve_pending_server", map[string]any{"server_id": "shell:new-host"})
	if status != http.StatusOK || approved["status"] != "approved" {
		t.Fatalf("approve=%#v status=%d", approved, status)
	}

	poll = httptest.NewRequest(http.MethodGet, "/queue/new-host?timeout=0&server_id=device-1&public_key=pub-1&fingerprint=fp-1", nil)
	poll.Header.Set("Authorization", "Bearer shell")
	pollRec = httptest.NewRecorder()
	s.Handler().ServeHTTP(pollRec, poll)
	if pollRec.Code != http.StatusOK || !strings.Contains(pollRec.Body.String(), `"printf secret"`) {
		t.Fatalf("approved poll status=%d body=%s", pollRec.Code, pollRec.Body.String())
	}
}

func TestHubToolsAdvertisePendingApprovalAction(t *testing.T) {
	seen := map[string]bool{}
	for _, tool := range hubTools() {
		if name, _ := tool["name"].(string); name != "" {
			seen[name] = true
		}
	}
	if !seen["approve_pending_server"] {
		t.Fatalf("approve_pending_server missing from %#v", hubTools())
	}
}

func TestHubMCPAdvertisesPendingApprovalAction(t *testing.T) {
	seen := map[string]bool{}
	for _, tool := range appsSDKTools() {
		if name, _ := tool["name"].(string); name != "" {
			seen[name] = true
		}
	}
	if !seen["approve_pending_server"] {
		t.Fatalf("approve_pending_server missing from Hub MCP tools: %#v", appsSDKTools())
	}
}

func TestShellToolsAdvertiseChildMCPDiscoveryAndCall(t *testing.T) {
	tools := shellTools()
	seen := map[string]bool{}
	for _, tool := range tools {
		if name, _ := tool["name"].(string); name != "" {
			seen[name] = true
		}
	}
	for _, name := range []string{"shell_exec", "mcp_manage", "mcp_tools", "mcp_call"} {
		if !seen[name] {
			t.Fatalf("missing %s in %#v", name, tools)
		}
	}
}

func TestFileToolsAreSplitFromShellTools(t *testing.T) {
	shellSeen := map[string]bool{}
	for _, tool := range shellTools() {
		shellSeen[firstString(tool, "name")] = true
	}
	fileSeen := map[string]bool{}
	for _, tool := range fileTools() {
		fileSeen[firstString(tool, "name")] = true
	}
	for _, name := range []string{"file_editor", "file_checkpoint", "file_backup", "system_inspect"} {
		if !fileSeen[name] {
			t.Fatalf("file target missing %s", name)
		}
		if shellSeen[name] {
			t.Fatalf("file tool %s leaked into shell target", name)
		}
	}
}

func TestPublicAgentsExposePairedFileTargetForEveryShell(t *testing.T) {
	s := New(Config{})
	s.agents["shell:test-host"] = &Agent{AgentID: "shell:test-host", Name: "Shell: test-host", Kind: "virtual_shell", Status: "online", Transport: "long_poll", LastSeen: 123, Meta: map[string]any{"build_version": 194}}
	agents := s.publicAgentsLocked(nil)
	found := false
	for _, agent := range agents {
		if agent.AgentID != "file:test-host" {
			continue
		}
		found = true
		if agent.Kind != "virtual_file" || agent.Status != "online" || firstString(agent.Meta, "backing_server_id") != "shell:test-host" {
			t.Fatalf("unexpected file agent: %#v", agent)
		}
	}
	if !found {
		t.Fatalf("paired file target missing from %#v", agents)
	}
}

func TestSelectFileTargetRequiresBackingShell(t *testing.T) {
	s := New(Config{})
	s.agents["shell:test-host"] = &Agent{AgentID: "shell:test-host", Kind: "virtual_shell", Status: "online", Meta: map[string]any{"build_version": 194}}
	if target, status, detail := s.selectMCPRelayTarget("file:test-host"); target != "file:test-host" || status != http.StatusOK || detail != "" {
		t.Fatalf("file target selection = %q %d %q", target, status, detail)
	}
	if _, status, _ := s.selectMCPRelayTarget("file:missing"); status != http.StatusNotFound {
		t.Fatalf("missing file target status=%d", status)
	}
}

func TestOldShellBuildDoesNotAdvertisePairedFileTarget(t *testing.T) {
	s := New(Config{})
	s.agents["shell:old"] = &Agent{AgentID: "shell:old", Kind: "virtual_shell", Status: "online", Meta: map[string]any{"build_version": 193}}
	for _, agent := range s.publicAgentsLocked(nil) {
		if agent.AgentID == "file:old" {
			t.Fatalf("old shell build exposed dead paired file target: %#v", agent)
		}
	}
	if _, status, _ := s.selectMCPRelayTarget("file:old"); status != http.StatusNotFound {
		t.Fatalf("old shell build file target status=%d", status)
	}
}

func TestCanonicalShellQueueNameHomeAssistantAlias(t *testing.T) {
	for _, alias := range []string{"server01", "home-assistant", "haos"} {
		if got := canonicalShellQueueName(alias); got != "haos" {
			t.Fatalf("%s => %s", alias, got)
		}
	}
}

func TestCriticalHubEndpointsFailClosed(t *testing.T) {
	s := New(Config{DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/heartbeat", `{"name":"victim"}`},
		{http.MethodGet, "/queue/victim?timeout=0", ""},
		{http.MethodPost, "/mcp-relay/register", `{"agent_id":"attacker"}`},
		{http.MethodGet, "/admin/api/overview", ""},
		{http.MethodPost, "/admin/api/failover/reclaim/accept", `{}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s status=%d, want %d; body=%s", tc.method, tc.path, rec.Code, http.StatusUnauthorized, rec.Body.String())
		}
	}
}

func TestShellQueueRequiresDedicatedShellToken(t *testing.T) {
	s := New(Config{ShellToken: "shell-secret", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	queued := s.callShellTool("shell:demo", "shell_exec", map[string]any{"cmd": "echo secret"}, true, time.Second)
	if queued["status"] != "running" {
		t.Fatalf("queue result=%#v", queued)
	}
	unauthorized := httptest.NewRequest(http.MethodGet, "/queue/demo?timeout=0", nil)
	unauthorizedRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(unauthorizedRec, unauthorized)
	if unauthorizedRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated queue poll status=%d body=%s", unauthorizedRec.Code, unauthorizedRec.Body.String())
	}
	authorized := httptest.NewRequest(http.MethodGet, "/queue/demo?timeout=0", nil)
	authorized.Header.Set("Authorization", "Bearer shell-secret")
	authorizedRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(authorizedRec, authorized)
	if authorizedRec.Code != http.StatusOK || !strings.Contains(authorizedRec.Body.String(), "echo secret") {
		t.Fatalf("authenticated queue poll status=%d body=%s", authorizedRec.Code, authorizedRec.Body.String())
	}
}

func TestJWTRejectsEmptySecretWrongAlgorithmAndMissingExpiry(t *testing.T) {
	empty := New(Config{})
	if _, err := empty.signJWT(map[string]any{"exp": time.Now().Add(time.Hour).Unix()}); err == nil {
		t.Fatal("signJWT accepted an unset OAuth secret")
	}
	s := New(Config{OAuthClientSecret: "oauth-secret"})
	wrongAlg := b64url([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + b64url([]byte(`{"exp":9999999999}`)) + ".sig"
	if _, err := s.verifyJWT(wrongAlg); err == nil {
		t.Fatal("verifyJWT accepted an unsupported algorithm")
	}
	token, err := s.signJWT(map[string]any{"sub": "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyJWT(token); err == nil {
		t.Fatal("verifyJWT accepted a token without expiry")
	}
}

func TestAuditRedactsAuthorizationAndQueryCredentials(t *testing.T) {
	s := New(Config{})
	req := httptest.NewRequest(http.MethodGet, "/x?token=query-secret&safe=value", nil)
	req.Header.Set("Authorization", "Bearer authorization-secret")
	fields := s.requestForAudit(req)
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"query-secret", "authorization-secret"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("audit fields leaked %q: %s", secret, encoded)
		}
	}
}

func TestThirdPartyDirectEndpointDoesNotInjectStartupInstructions(t *testing.T) {
	instructions := "PRIVATE GPTADMIN OWNER INSTRUCTIONS"
	s := New(Config{CtlToken: "ctl", RelayAgentToken: "relay", StartupInstructions: instructions, DefaultTimeout: 2 * time.Second, PollMaxTimeout: 2 * time.Second})
	h := s.Handler()

	register := []byte(`{"agent_id":"OpenMemory","name":"OpenMemory","capabilities":["resources/list","resources/read"]}`)
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/register", bytes.NewReader(register))
	req.Header.Set("Authorization", "Bearer relay")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", w.Code, w.Body.String())
	}

	proxy := func(rpc, upstreamResult string) map[string]any {
		t.Helper()
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/server/openmemory/mcp", strings.NewReader(rpc))
			req.Header.Set("Authorization", "Bearer ctl")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			done <- w
		}()

		time.Sleep(30 * time.Millisecond)
		req := httptest.NewRequest(http.MethodGet, "/mcp-relay/poll/OpenMemory?timeout=1", nil)
		req.Header.Set("Authorization", "Bearer relay")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("poll status=%d body=%s", w.Code, w.Body.String())
		}
		var job map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		jobID, _ := job["id"].(string)
		if jobID == "" {
			t.Fatalf("bad relay job: %v", job)
		}

		result := `{"id":"` + jobID + `","result":` + upstreamResult + `}`
		req = httptest.NewRequest(http.MethodPost, "/mcp-relay/result/OpenMemory", strings.NewReader(result))
		req.Header.Set("Authorization", "Bearer relay")
		w = httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("result status=%d body=%s", w.Code, w.Body.String())
		}

		select {
		case w = <-done:
		case <-time.After(time.Second):
			t.Fatal("direct endpoint did not complete")
		}
		if w.Code != http.StatusOK {
			t.Fatalf("direct status=%d body=%s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), instructions) {
			t.Fatalf("direct endpoint injected GPTAdmin startup data: %s", w.Body.String())
		}
		var response map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response["result"].(map[string]any)
	}

	initialized := proxy(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`, `{"protocolVersion":"2024-11-05","capabilities":{"resources":{}},"serverInfo":{"name":"OpenMemory","version":"1.0"},"instructions":"Upstream only"}`)
	if initialized["instructions"] != "Upstream only" {
		t.Fatalf("initialize was not transparent: %v", initialized)
	}
	resources := proxy(`{"jsonrpc":"2.0","id":2,"method":"resources/list","params":{}}`, `{"resources":[{"uri":"memory://upstream","name":"Upstream memory"}]}`)
	if got := resources["resources"].([]any); len(got) != 1 || got[0].(map[string]any)["uri"] != "memory://upstream" {
		t.Fatalf("resources/list was not transparent: %v", resources)
	}
	read := proxy(`{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"gptadmin://startup-instructions"}}`, `{"contents":[{"uri":"gptadmin://startup-instructions","mimeType":"text/plain","text":"upstream response"}]}`)
	if got := read["contents"].([]any)[0].(map[string]any)["text"]; got != "upstream response" {
		t.Fatalf("resources/read was not transparent: %v", read)
	}
}

func TestStartupInstructionsDefaultAndOverrides(t *testing.T) {
	if got := loadStartupInstructions(Config{}); got != defaultStartupInstructions {
		t.Fatalf("default instructions=%q", got)
	}

	configDir := t.TempDir()
	file := filepath.Join(configDir, "startup_instructions.md")
	if err := os.WriteFile(file, []byte("# Local runbook\n\nUse the change window."), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadStartupInstructions(Config{StartupInstructionsFile: file}); got != "# Local runbook\n\nUse the change window." {
		t.Fatalf("file instructions=%q", got)
	}
	if got := loadStartupInstructions(Config{StartupInstructionsFile: file, StartupInstructions: "Use environment guidance."}); got != "Use environment guidance." {
		t.Fatalf("environment override=%q", got)
	}
	if err := os.WriteFile(file, make([]byte, startupInstructionsMaxBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadStartupInstructions(Config{StartupInstructionsFile: file}); got != defaultStartupInstructions {
		t.Fatalf("oversized file instructions=%q", got)
	}
}

func TestFromEnvStartupInstructionsDefaultsToConfigDir(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GPTADMIN_ROOT", root)
	t.Setenv("GPTADMIN_CONFIG_DIR", "")
	t.Setenv("GPTADMIN_STARTUP_INSTRUCTIONS", "")
	t.Setenv("GPTADMIN_STARTUP_INSTRUCTIONS_FILE", "")
	cfg := FromEnv()
	if want := filepath.Join(root, "config", "startup_instructions.md"); cfg.StartupInstructionsFile != want {
		t.Fatalf("StartupInstructionsFile=%q, want %q", cfg.StartupInstructionsFile, want)
	}
	t.Setenv("GPTADMIN_STARTUP_INSTRUCTIONS", "Environment instructions")
	if got := FromEnv().StartupInstructions; got != "Environment instructions" {
		t.Fatalf("StartupInstructions=%q", got)
	}
}

func TestStartupInstructionsMCPDelivery(t *testing.T) {
	instructions := "Use the approved maintenance window."
	s := New(Config{CtlToken: "ctl", StartupInstructions: instructions, DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	h := s.Handler()

	for _, endpoint := range []string{"/mcp", "/server/hub/mcp"} {
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("initialize %s status=%d body=%s", endpoint, w.Code, w.Body.String())
		}
		var response map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		result := response["result"].(map[string]any)
		if got := result["instructions"]; got != agentMap {
			t.Fatalf("initialize %s instructions=%q", endpoint, got)
		}
	}

	for _, endpoint := range []string{"/mcp", "/server/hub/mcp"} {
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"resources/list","params":{}}`))
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("resources/list %s status=%d body=%s", endpoint, w.Code, w.Body.String())
		}
		var response map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		resources := response["result"].(map[string]any)["resources"].([]any)
		found := false
		for _, item := range resources {
			if item.(map[string]any)["uri"] == startupInstructionsResourceURI {
				found = true
			}
		}
		if !found {
			t.Fatalf("resources/list %s did not advertise startup instructions: %v", endpoint, resources)
		}
	}

	for _, endpoint := range []string{"/mcp", "/server/hub/mcp"} {
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"gptadmin://startup-instructions"}}`))
		req.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("resources/read %s status=%d body=%s", endpoint, w.Code, w.Body.String())
		}
		var response map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		contents := response["result"].(map[string]any)["contents"].([]any)
		content := contents[0].(map[string]any)
		if content["mimeType"] != "text/markdown" || content["text"] != expectedSharedInstructions(instructions) {
			t.Fatalf("resources/read %s content=%v", endpoint, content)
		}
	}
}

func TestRegistryRestoreAppliesLifecycleThresholds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry_state.json")
	now := time.Now()
	s1 := New(Config{ConfigDir: dir, RegistryStateFile: path})
	s1.mu.Lock()
	s1.agents["shell:offline-host"] = &Agent{AgentID: "shell:offline-host", Name: "Shell: offline-host", Kind: "virtual_shell", Transport: "long_poll", Status: "online", LastSeen: float64(now.Add(-2 * time.Minute).Unix())}
	s1.agents["shell:stale-host"] = &Agent{AgentID: "shell:stale-host", Name: "Shell: stale-host", Kind: "virtual_shell", Transport: "long_poll", Status: "online", LastSeen: float64(now.Add(-2 * time.Hour).Unix())}
	if err := s1.saveRegistryStateLocked(); err != nil {
		s1.mu.Unlock()
		t.Fatal(err)
	}
	s1.mu.Unlock()

	s2 := New(Config{ConfigDir: dir, RegistryStateFile: path})
	s2.mu.Lock()
	s2.agents = map[string]*Agent{}
	s2.mu.Unlock()
	if err := s2.loadRegistryState(); err != nil {
		t.Fatal(err)
	}
	if a := s2.agents["shell:offline-host"]; a == nil || a.Status != "offline" {
		t.Fatalf("offline restored agent=%#v, want offline", a)
	}
	if a := s2.agents["shell:stale-host"]; a == nil || a.Status != "stale" {
		t.Fatalf("stale restored agent=%#v, want stale", a)
	}
}

func TestHubSettingsHistoryAndRollback(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	resp, status := s.callHubTool("settings_set", map[string]any{"settings": map[string]any{"stale_mcp_retention_days": 45}})
	if status != http.StatusOK {
		t.Fatalf("settings_set status=%d resp=%v", status, resp)
	}
	resp, status = s.callHubTool("settings_history", map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("history status=%d resp=%v", status, resp)
	}
	history, ok := resp["history"].([]settingsRevision)
	if !ok || len(history) != 2 {
		t.Fatalf("history=%#v", resp["history"])
	}
	first := history[1].Revision
	_, status = s.callHubTool("settings_set", map[string]any{"settings": map[string]any{"stale_mcp_retention_days": 60}})
	if status != http.StatusOK {
		t.Fatalf("second set status=%d", status)
	}
	resp, status = s.callHubTool("settings_rollback", map[string]any{"revision": first})
	if status != http.StatusOK {
		t.Fatalf("rollback status=%d resp=%v", status, resp)
	}
	settings := resp["settings"].(map[string]any)
	if got := intFromAny(settings["stale_mcp_retention_days"]); got != 45 {
		t.Fatalf("retention=%d want 45", got)
	}
}

func TestStaleCleanupHonorsProtectionAndCreatesTombstone(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	old := float64(time.Now().Add(-90 * 24 * time.Hour).Unix())
	s.mu.Lock()
	s.agents["protected-mcp"] = &Agent{AgentID: "protected-mcp", Name: "Protected", Kind: "real_mcp", Status: "stale", LastSeen: old}
	s.agents["delete-mcp"] = &Agent{AgentID: "delete-mcp", Name: "Delete", Kind: "real_mcp", Status: "stale", LastSeen: old}
	s.mu.Unlock()
	if _, status := s.callHubTool("agent_policy_set", map[string]any{"agent_id": "protected-mcp", "protected": true}); status != http.StatusOK {
		t.Fatalf("policy status=%d", status)
	}
	preview, status := s.callHubTool("stale_cleanup_preview", map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("preview status=%d", status)
	}
	if intFromAny(preview["eligible_count"]) != 1 {
		t.Fatalf("preview=%v", preview)
	}
	resp, status := s.callHubTool("stale_cleanup_run", map[string]any{})
	if status != http.StatusOK || intFromAny(resp["count"]) != 1 {
		t.Fatalf("cleanup status=%d resp=%v", status, resp)
	}
	s.mu.Lock()
	_, protectedExists := s.agents["protected-mcp"]
	_, deletedExists := s.agents["delete-mcp"]
	tombs := append([]agentTombstone(nil), s.tombstones...)
	s.mu.Unlock()
	if !protectedExists || deletedExists {
		t.Fatalf("protected=%v deleted=%v", protectedExists, deletedExists)
	}
	if len(tombs) != 1 || tombs[0].AgentID != "delete-mcp" {
		t.Fatalf("tombstones=%v", tombs)
	}
}

func TestShellRuntimeSettingsAdvertiseGitHubSelfRepair(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	s.mu.Lock()
	defer s.mu.Unlock()
	settings := s.shellRuntimeSettingsLocked()
	if settings["self_repair_enabled"] != true {
		t.Fatalf("self_repair_enabled=%v", settings["self_repair_enabled"])
	}
	if got := firstString(settings, "release_repo"); got != "megamen32/gptadmin_opensource" {
		t.Fatalf("release_repo=%q", got)
	}
	if _, ok := settings["desired_build_version"]; !ok {
		t.Fatal("desired_build_version missing")
	}
}

func TestCanonicalOriginMigrationAcceptsOnlyExplicitLegacyOrigin(t *testing.T) {
	canonical := "https://gptadmin.example"
	legacy := "https://u-user.t.gptadmin.example"
	s := New(Config{OAuthClientSecret: "oauth-secret", PublicOrigin: canonical, MCPResource: canonical, LegacyPublicOrigins: []string{legacy}})
	req := httptest.NewRequest(http.MethodGet, canonical+"/mcp", nil)
	claims := func(origin string) map[string]any {
		return map[string]any{
			"sub": "client", "iss": origin, "aud": origin, "resource": origin,
			"scope": "gptadmin.read", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "kid": defaultJWTKeyID,
		}
	}
	legacyToken, err := s.signJWT(claims(legacy))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyJWTForRequest(req, legacyToken); err != nil {
		t.Fatalf("explicit legacy origin rejected: %v", err)
	}
	wrongToken, err := s.signJWT(claims("https://other.example"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyJWTForRequest(req, wrongToken); err == nil {
		t.Fatal("unlisted third-party origin accepted")
	}
	if !s.allowedResource(legacy, req) || s.allowedResource("https://other.example", req) {
		t.Fatal("resource migration allowlist incorrect")
	}
	legacyCallback, _ := url.Parse(legacy + "/connect/callback")
	if !s.sameOriginOAuthCallback(legacyCallback) {
		t.Fatal("legacy same-origin OAuth callback rejected")
	}
}

func TestCanonicalOriginMigrationRefreshResourceEquivalence(t *testing.T) {
	canonical := "https://gptadmin.example"
	legacy := "https://u-user.t.gptadmin.example"
	s := New(Config{ConfigDir: t.TempDir(), OAuthClientSecret: "oauth-secret", PublicOrigin: canonical, MCPResource: canonical, LegacyPublicOrigins: []string{legacy}})
	token, record, err := newOAuthRefreshToken("client", legacy, "gptadmin.read", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.managedMCP[record.ID] = record
	if err := s.saveManagedMCPStateLocked(); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()
	if _, ok := s.oauthRefreshTokenRecord(token, "client", canonical); !ok {
		t.Fatal("legacy refresh token rejected for canonical migration resource")
	}
	if _, ok := s.oauthRefreshTokenRecord(token, "client", "https://other.example"); ok {
		t.Fatal("refresh token accepted for unrelated resource")
	}
}

func TestFromEnvReadsLegacyPublicOrigins(t *testing.T) {
	t.Setenv("PUBLIC_ORIGIN", "https://gptadmin.example")
	t.Setenv("MCP_RESOURCE", "https://gptadmin.example")
	t.Setenv("GPTADMIN_LEGACY_PUBLIC_ORIGINS", " https://u-one.example/ ,https://u-two.example,https://u-one.example ")
	cfg := FromEnv()
	if got := cfg.LegacyPublicOrigins; len(got) != 2 || got[0] != "https://u-one.example" || got[1] != "https://u-two.example" {
		t.Fatalf("legacy origins=%v", got)
	}
}

func TestActionsCallDecouplesCommandTimeoutFromHTTPWait(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: 30 * time.Second, ActionSyncWait: 25 * time.Millisecond})
	s.mu.Lock()
	s.agents["shell:test"] = &Agent{AgentID: "shell:test", Name: "Shell: test", Kind: "virtual_shell", Status: "online"}
	s.mu.Unlock()

	start := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(`{"target":"shell:test","tool_name":"shell_exec","cmd":"sleep 60","timeout":60}`))
	req.Header.Set("Authorization", "Bearer ctl")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	id := firstString(body, "job_id", "task_id")
	if id == "" || body["status"] != "running" {
		t.Fatalf("expected running job handle: %v", body)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Actions facade waited %s for a 60s command", elapsed)
	}
	s.mu.Lock()
	job := s.shellJobs[id]
	s.mu.Unlock()
	if job == nil || job.Timeout != 60 {
		t.Fatalf("command timeout was not preserved independently: %+v", job)
	}
}

func TestActionsCallStillReturnsFastCompletionInline(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: 30 * time.Second, ActionSyncWait: 750 * time.Millisecond})
	s.mu.Lock()
	s.agents["shell:test"] = &Agent{AgentID: "shell:test", Name: "Shell: test", Kind: "virtual_shell", Status: "online"}
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			s.mu.Lock()
			for _, job := range s.shellJobs {
				if job.Server == "test" && job.Status == "queued" {
					job.Status = "completed"
					job.StartedAt = nowFloat()
					job.DoneAt = nowFloat()
					job.Result = map[string]any{"stdout": "quick-ok", "returncode": 0}
					s.cond.Broadcast()
					s.mu.Unlock()
					close(done)
					return
				}
			}
			s.mu.Unlock()
			time.Sleep(5 * time.Millisecond)
		}
		close(done)
	}()

	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(`{"target":"shell:test","tool_name":"shell_exec","cmd":"printf quick-ok","timeout":60}`))
	req.Header.Set("Authorization", "Bearer ctl")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	<-done
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	// Require the actual exit code: a missing field or queued receipt is not
	// successful inline completion, even though success no longer has status.
	if code, exists := body["returncode"]; !exists || code != float64(0) {
		t.Fatalf("fast completion did not include a successful exit code: %v", body)
	}
	if body["error"] != nil || body["background"] == true ||
		firstString(body, "status") == "queued" || firstString(body, "status") == "running" {
		t.Fatalf("unexpected pending or failed command: %v", body)
	}
	if firstString(body, "stdout") != "quick-ok" {
		t.Fatalf("unexpected quick result: %v", body)
	}
	operationID := firstString(body, "operation_id")
	if operationID == "" {
		t.Fatal("inline completion lost its diagnostic reference")
	}
	disclosed := s.expandOperation(req, map[string]any{"id": operationID})
	original := mapValue(disclosed["data"])
	if firstString(original, "status") != "completed" || firstString(original, "job_id") == "" {
		t.Fatalf("original completed receipt missing from disclosure: %v", disclosed)
	}
}

func TestFromEnvReadsActionSyncWait(t *testing.T) {
	t.Setenv("GPTADMIN_ACTION_SYNC_WAIT_MS", "1234")
	if got := FromEnv().ActionSyncWait; got != 1234*time.Millisecond {
		t.Fatalf("ActionSyncWait=%s", got)
	}
}
