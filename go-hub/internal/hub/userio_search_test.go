package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

type personalReader struct{ localSchemaReaderStub }

func verifyPersonalRootCall(t *testing.T, s *Server, bearers ...string) {
	t.Helper()
	const target = "mcp:shell:qa:PersonalQA"
	token := strings.Repeat("q", 32)
	var calls atomic.Int32
	var denyList atomic.Bool
	var unavailable atomic.Bool
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(405)
			return
		}
		if req["id"] == nil {
			w.WriteHeader(202)
			return
		}
		params := mapValue(req["params"])
		result := map[string]any{}
		switch req["method"] {
		case "initialize":
			result = map[string]any{"protocolVersion": params["protocolVersion"], "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "qa", "version": "1"}}
		case "tools/list":
			if unavailable.Load() {
				http.Error(w, "SECRET_CHILD_RESPONSE", http.StatusServiceUnavailable)
				return
			}
			if denyList.Load() {
				http.Error(w, "SECRET_CHILD_RESPONSE", http.StatusUnauthorized)
				return
			}
			tools := []any{}
			if params["cursor"] == nil {
				for n := 0; n < 120; n++ {
					tools = append(tools, map[string]any{"name": fmt.Sprintf("qa.send_%d", n), "inputSchema": map[string]any{"type": "object"}})
				}
				result["nextCursor"] = "second"
			} else if params["cursor"] == "second" {
				for _, name := range []string{"userio.accounts.list", "userio.messages.scheduled_list"} {
					tools = append(tools, map[string]any{"name": name, "inputSchema": map[string]any{"type": "object"}})
				}
			} else {
				w.WriteHeader(400)
				return
			}
			result["tools"] = tools
		case "tools/call":
			if params["name"] != "userio.messages.scheduled_list" && params["name"] != "userio.accounts.list" {
				w.WriteHeader(400)
				return
			}
			calls.Add(1)
			result = codeModeShellResult(map[string]any{"read": params["name"], "queue": "qa-empty"})
		default:
			w.WriteHeader(400)
			return
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": result}
		if params["cursor"] == "second" {
			w.Header().Set("Content-Type", "text/event-stream")
			data, _ := json.Marshal(reply)
			fmt.Fprintf(w, "data: %s\n\n", data)
			return
		}
		writeJSON(w, 200, reply)
	}))
	defer child.Close()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	dir := t.TempDir()
	registry := filepath.Join(dir, "agents.json")
	if err := os.WriteFile(registry, []byte(fmt.Sprintf(`[{"ref":"PersonalQA","transport":"streamable-http","url":%q,"enabled":true,"owner_profile_id":"owner-superuser"}]`, child.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	executor := shell.New(shell.Config{Name: "qa", HubURL: ts.URL, BaseURL: ts.URL, Token: token, IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), MCPConfig: registry, QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, PollInterval: time.Second, HeartbeatEnabled: true, HeartbeatInterval: time.Second, DefaultHome: dir, DefaultCwd: dir})
	name, identity, err := executor.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterLocalExecutor(name, identity, token); err != nil {
		t.Fatal(err)
	}
	s.SetNodeRuntimeCounters(executor)
	ready := make(chan struct{}, 1)
	executor.SetLocalCatalogSink(func(children []map[string]any) {
		s.UpdateLocalChildCatalog(name, children)
		if len(children) > 0 {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- executor.ListenAndServeContext(ctx) }()
	defer func() { cancel(); executor.StopCallbacks(); <-done; executor.Close() }()
	select {
	case <-ready:
	case <-time.After(8 * time.Second):
		t.Fatal("missing local catalog")
	}
	var expected int32
	for _, bearer := range bearers {
		call := func(name string, args map[string]any) map[string]any {
			w := oauthInventoryRequest(t, s, "POST", "/mcp", bearer, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
			var reply map[string]any
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
				t.Fatalf("%s HTTP %d", name, w.Code)
			}
			return mapValue(mapValue(reply["result"])["structuredContent"])
		}
		for _, tool := range []string{"userio.accounts.list", "userio.messages.scheduled_list"} {
			search := call("search", map[string]any{"target": target, "query": tool})
			if !searchContainsName(search, tool) || !searchContainsName(call("search", map[string]any{"query": tool}), tool) {
				t.Fatalf("HTTP search status=%v", search["status"])
			}
			schema := call("schema", map[string]any{"target": target, "tool": tool, "context": search["context"]})
			if schema["status"] == "failed" || len(schema) == 0 {
				t.Fatal("HTTP schema unavailable")
			}
			out := call("exec", map[string]any{"code": fmt.Sprintf("return await mcp.call(%q,%q,{});", target, tool), "context": search["context"]})
			data, _ := json.Marshal(out)
			expected++
			if !strings.Contains(string(data), "qa-empty") || !strings.Contains(string(data), tool) || calls.Load() != expected {
				t.Fatalf("HTTP exec status=%v code=%v calls=%d", out["status"], mapValue(out["error"])["code"], calls.Load())
			}
		}
		if expected == int32(2*len(bearers)) {
			denyList.Store(true)
			failure := call("schema", map[string]any{"target": target, "detail": "full"})
			diagnostic := mapValue(mapValue(failure["error"])["diagnostic"])
			body, _ := json.Marshal(failure)
			if diagnostic["reason_code"] != "child_authorization_required" || strings.Contains(string(body), "SECRET_CHILD_RESPONSE") {
				t.Fatalf("HTTP schema status=%v reason=%v", failure["status"], diagnostic["reason_code"])
			}
			denyList.Store(false)
			recovered := call("schema", map[string]any{"target": target, "detail": "full"})
			if recovered["status"] != "completed" || len(searchChildToolMaps(mapValue(recovered["response"])["tools"])) != 122 || calls.Load() != expected {
				t.Fatalf("next explicit catalog read did not recover: status=%v reason=%v", recovered["status"], mapValue(mapValue(recovered["error"])["diagnostic"])["reason_code"])
			}
			unavailable.Store(true)
			failure = call("schema", map[string]any{"target": target, "detail": "full"})
			body, _ = json.Marshal(failure)
			if failure["status"] != "failed" || strings.Contains(string(body), "SECRET_CHILD_RESPONSE") {
				t.Fatal("unavailable catalog did not fail privately")
			}
			unavailable.Store(false)
			recovered = call("schema", map[string]any{"target": target, "detail": "full"})
			if recovered["status"] != "completed" || len(searchChildToolMaps(mapValue(recovered["response"])["tools"])) != 122 || calls.Load() != expected {
				t.Fatalf("catalog after 503: %v", mapValue(mapValue(recovered["error"])["diagnostic"])["reason_code"])
			}
		}
	}
}

func (*personalReader) DirectChildTools(_ context.Context, args map[string]any) (map[string]any, error) {
	if firstString(args, "_connection_scope") == "" || firstString(args, "_connection_instance") != "generation" {
		return nil, fmt.Errorf("unmanaged")
	}
	return map[string]any{"structuredContent": map[string]any{"tools": []map[string]any{{"name": "userio.messages.scheduled_list", "inputSchema": map[string]any{"type": "object"}}}}}, nil
}

func TestReconnectedOAuthOwnerDiscoversOnlyOwnPersonalMCP(t *testing.T) {
	s := managedProbeFixture(t)
	s.cfg.OAuthClientSecret = "fixture-signing-key"
	s.agents["shell:probe"].Meta["approved"] = true
	s.localExecutors = map[string]map[string]string{"shell:probe": {"fixture": "executor"}}
	s.localExecutorTokens = map[string]string{"shell:probe": "fixture-executor-token"}
	child := mapValue(sliceValue(s.agents["shell:probe"].Meta["mcp_agents"])[0])
	child["catalog_config_digest"] = "fixture-credential-digest"
	child["owner_profile_id"] = "owner-superuser"
	s.accessProfiles["owner-superuser"] = AccessProfile{ID: "owner-superuser", Version: 1, AccessMode: accessModeFull, AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}}
	claims := map[string]any{"client_id": "fixture", "jti": "oauth-token", "access_mode": "full", "scope": "gptadmin.read gptadmin.exec"}
	for _, role := range []string{"client", "owner", "client"} {
		s.oauthClients[oauthConnectionID(claims)] = oauthClientMetadata{Role: role}
		r := requestWithAuthClaims(httptest.NewRequest("POST", "/mcp", nil), claims)
		if !s.bindAuthenticatedAccessProfile(httptest.NewRecorder(), r, claims) {
			t.Fatal("auth")
		}
		if _, bound := AccessProfileFromRequest(r); bound {
			t.Fatal("must not change unrestricted OAuth profile binding")
		}
		args := map[string]any{"query": "mcp:shell:probe:private", "detail": "full"}
		result := mapValue(s.presentTokenOutput(r, "discover", args, s.appsSDKCallRawForRequest(r, "discover", args)))
		found := false
		for _, row := range outputRows(result["servers"]) {
			if firstString(mapValue(row), "server_id") == "mcp:shell:probe:private" {
				if firstString(mapValue(mapValue(row)["managed_connection"]), "endpoint") == "" {
					t.Fatal("personal discovery lacks managed endpoint")
				}
				found = true
			}
		}
		if found != (role == "owner") {
			t.Errorf("role %s discovery=%v", role, found)
		}
	}
}

func TestOwnerRootPersonalChild(t *testing.T) {
	s := managedProbeFixture(t)
	s.cfg.OAuthClientSecret = "fixture-signing-key"
	s.agents["shell:probe"].Meta["approved"] = true
	child := mapValue(sliceValue(s.agents["shell:probe"].Meta["mcp_agents"])[0])
	child["catalog_config_digest"] = "fixture-credential"
	s.localExecutors = map[string]map[string]string{"shell:probe": {"server_id": "executor"}}
	s.localExecutorTokens = map[string]string{"shell:probe": "fixture-token"}
	s.nodeRuntime = &personalReader{}
	const target = "mcp:shell:probe:private"
	for _, tc := range []struct {
		profile, role string
		want          bool
	}{{"probe-owner", "", false}, {"other-owner", "owner", false}, {"probe-owner", "owner", true}} {
		// A catalog read subscribes this caller; its background refresh
		// authenticates again, so the record is replaced under the server lock.
		s.mu.Lock()
		record := s.managedMCP[tc.profile]
		record.Role = tc.role
		s.managedMCP[tc.profile] = record
		s.mu.Unlock()
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+tc.profile)
		if !s.mcpAuth(httptest.NewRecorder(), r) {
			t.Fatal("auth")
		}
		args := map[string]any{"target": target, "query": "userio.messages.scheduled_list"}
		schema := mapValue(s.appsSDKCallRawForRequest(r, "schema", args))
		if (schema["status"] == "completed") != tc.want {
			t.Errorf("schema: owner=%v status=%v", tc.want, schema["status"])
		}
		rows, _ := s.childSearchCatalogForRequest(r, target)
		if (len(rows) > 0) != tc.want {
			t.Errorf("catalog: owner=%v rows=%d", tc.want, len(rows))
		}
		global, _ := s.childSearchCatalogForRequest(r, "")
		if (len(global) > 0) != tc.want {
			t.Errorf("unfiltered search: owner=%v rows=%d", tc.want, len(global))
		}
		resp, status := s.executeMCPTool(r, target, "userio.accounts.list", map[string]any{}, true, time.Second, "")
		if !tc.want {
			if status != http.StatusForbidden {
				t.Errorf("unexpected call status %d", status)
			}
			continue
		}
		s.mu.Lock()
		job := s.shellJobs[firstString(resp, "job_id")]
		valid := job != nil && job.ToolName == "mcp_call" && firstString(job.Arguments, "_connection_scope") != "" && firstString(job.Arguments, "_connection_instance") == "generation"
		s.mu.Unlock()
		if !valid {
			t.Errorf("missing scoped call, HTTP %d", status)
		}
		s.mu.Lock()
		child["catalog_digest"] = "changed"
		s.mu.Unlock()
		cache := s.childSearchCache()
		cache.refreshParent(s, "shell:probe")
		deadline := time.Now().Add(time.Second)
		for {
			result := s.searchToolsForRequest(r, map[string]any{"query": "userio.messages.scheduled_list"})
			if searchContainsName(result, "userio.messages.scheduled_list") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("personal catalog not refreshed by heartbeat")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func TestScheduledToolSearch(t *testing.T) {
	i, err := newToolSearchIndex()
	if err != nil {
		t.Fatal(err)
	}
	defer i.db.Close()
	var rows []map[string]any
	for n := 0; n < 120; n++ {
		rows = append(rows, map[string]any{"target": "other", "name": fmt.Sprintf("message_send_%d", n), "description": "Telegram сообщения"})
	}
	// Descriptions are the published ones; they must not outrank the intent.
	live := map[string]string{
		"messages.scheduled_list":   "Read the live Telegram scheduled queue, including item IDs, album groups and versions.",
		"messages.scheduled_cancel": "Cancel one scheduled Telegram item by ID and version from scheduled_list. For an album cancel each item.",
		"messages.schedule":         "Schedule one reviewed Telegram draft natively. Prepare first; editable in Telegram. One draft per date.",
		"messages.scheduled_edit":   "Edit the text or caption of a scheduled Telegram item, or move a standalone post. Copy expected_version from scheduled_list.",
	}
	for _, name := range []string{"messages.scheduled_cancel", "messages.scheduled_edit", "messages.schedule", "messages.scheduled_list", "accounts.list", "messages.send"} {
		rows = append(rows, map[string]any{"target": "private", "name": "userio." + name, "description": live[name]})
	}
	for query, want := range map[string]string{"userio.messages.scheduled_list": "messages.scheduled_list", "показать отложенные посты Telegram": "messages.scheduled_list", "поставить публикацию на завтра": "messages.schedule", "перенести запланированный пост": "messages.scheduled_edit", "отменить отложенный пост": "messages.scheduled_cancel", "список аккаунтов": "accounts.list", "reschedule a post": "messages.scheduled_edit", "list scheduled messages": "messages.scheduled_list"} {
		hits, err := i.search(query, "", 3, rows)
		if err != nil || len(hits) == 0 || hits[0]["name"] != "userio."+want {
			t.Errorf("%q: %v %v", query, hits, err)
		}
	}
	if hits, err := i.search("userio.messages.scheduled_list", "other", 3, rows); err != nil || len(hits) != 0 {
		t.Error("exact tool leaked into unrelated results")
	}
}
