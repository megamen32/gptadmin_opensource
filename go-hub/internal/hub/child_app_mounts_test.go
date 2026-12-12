package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func appTool(name string, meta map[string]any) map[string]any {
	tool := map[string]any{"name": name, "inputSchema": map[string]any{"type": "object"}}
	if meta != nil {
		tool["_meta"] = meta
	}
	return tool
}

func uiMeta(uri string, visibility ...string) map[string]any {
	ui := map[string]any{}
	if uri != "" {
		ui["resourceUri"] = uri
	}
	if len(visibility) > 0 {
		items := []any{}
		for _, v := range visibility {
			items = append(items, v)
		}
		ui["visibility"] = items
	}
	return map[string]any{"ui": ui}
}

func TestPlanAppMountsMountsOnlyAppChildrenAndAppTools(t *testing.T) {
	const view = "ui://dom-mirror/browser-v1.html"
	children := []childAppTools{
		{ID: "mcp:shell:b:plain", Tools: []map[string]any{appTool("plain_tool", nil), appTool("app_only_but_no_view", uiMeta("", "app"))}},
		{ID: "mcp:shell:a:dom", Tools: []map[string]any{
			appTool("browser_open", uiMeta(view, "app", "model")),
			appTool("browser_snapshot", uiMeta("", "app", "model")),
			appTool("browser_action", uiMeta("", "app")),
			appTool("browser_click", uiMeta("", "model")),
			appTool("exec", uiMeta(view)),
			{"name": "browser_big", "inputSchema": map[string]any{"type": "object", "schema_truncated": true}, "_meta": uiMeta("", "app")},
		}},
		{ID: "mcp:shell:c:dup", Tools: []map[string]any{appTool("browser_open", uiMeta("ui://other/v.html"))}},
	}
	plan := planAppMounts(children, map[string]bool{"exec": true}, map[string]bool{})
	names := []string{}
	for _, tool := range plan.Tools {
		names = append(names, firstString(tool, "name"))
	}
	want := []string{"browser_open", "browser_snapshot", "browser_action", "app_only_but_no_view"}
	if len(names) != len(want) {
		t.Fatalf("mounted %v, want %v", names, want)
	}
	for i := range want {
		child := "mcp:shell:a:dom"
		if want[i] == "app_only_but_no_view" {
			child = "mcp:shell:b:plain"
		}
		if names[i] != want[i] || plan.ToolChild[want[i]] != child {
			t.Fatalf("mounted %v -> %v, want %v on the dom child", names, plan.ToolChild, want)
		}
	}
	if plan.URIChild[view] != "mcp:shell:a:dom" || len(plan.URIChild) != 1 {
		t.Fatalf("view routing wrong: %v", plan.URIChild)
	}
	if res := appMountResources(plan); len(res) != 1 || res[0]["mimeType"] != "text/html;profile=mcp-app" {
		t.Fatalf("resources wrong: %v", res)
	}
	if toolUIResource(map[string]any{"_meta": map[string]any{"ui/resourceUri": view}}) != view {
		t.Fatal("deprecated flat resourceUri key ignored")
	}
}

func TestPlanAppMountsDoesNotPromoteUnmarkedSibling(t *testing.T) {
	plan := planAppMounts([]childAppTools{{ID: "child", Tools: []map[string]any{
		appTool("open", uiMeta("ui://example/view")),
		appTool("unmarked", nil),
		appTool("empty_ui", uiMeta("")),
		appTool("flat_only", map[string]any{"ui/resourceUri": "ui://example/old"}),
		appTool("app_action", uiMeta("", "app")),
	}}}, nil, nil)
	if plan.ToolChild["open"] != "child" || plan.ToolChild["app_action"] != "child" {
		t.Fatalf("eligible tools missing: %v", plan.ToolChild)
	}
	if plan.ToolChild["unmarked"] != "" || plan.ToolChild["empty_ui"] != "" || plan.ToolChild["flat_only"] != "" {
		t.Fatalf("unmarked sibling promoted: %v", plan.ToolChild)
	}
}

func TestAppRootSelectionIsScoped(t *testing.T) {
	const target = "mcp:shell:host:child"
	for _, tc := range []struct {
		selection []string
		target    string
		tool      string
		want      bool
	}{
		{nil, target, "open", false},
		{[]string{"open", "*"}, target, "open", false},
		{[]string{target + "/open"}, target, "open", true},
		{[]string{target + "/*"}, target, "open", true},
		{[]string{target + "/open"}, target, "other", false},
		{[]string{target + "/*"}, target + "-other", "open", false},
	} {
		if got := rootToolSelected(AccessProfile{RootTools: &tc.selection}, tc.target, tc.tool); got != tc.want {
			t.Errorf("selection %v target %q tool %q: got %v", tc.selection, tc.target, tc.tool, got)
		}
	}
}

type appMountReader struct{}

func (appMountReader) ActiveCallbacks() int { return 0 }
func (appMountReader) OutboxPending() int   { return 0 }
func (appMountReader) DirectChildTools(context.Context, map[string]any) (map[string]any, error) {
	return map[string]any{"structuredContent": map[string]any{"tools": []map[string]any{
		appTool("browser_open", uiMeta("ui://dom-mirror/browser-v1.html", "app", "model")),
		appTool("browser_action", uiMeta("", "app")),
		appTool("browser_click", uiMeta("", "model")),
		appTool("browser_plain", nil),
	}}}, nil
}

func rootRPC(t *testing.T, s *Server, method string, params map[string]any) map[string]any {
	selection := []string{"mcp:shell:dom:dombrowser/*"}
	profile := AccessProfile{AccessMode: accessModeFull, AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}, RootTools: &selection}
	return rootRPCProfile(t, s, method, params, &profile)
}
func rootRPCProfile(t *testing.T, s *Server, method string, params map[string]any, profile *AccessProfile) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	r := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	if profile != nil {
		r = requestWithAccessProfile(r, *profile)
	}
	r.Header.Set("Authorization", "Bearer mount-owner")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	if version := firstString(mapValue(params["_meta"]), "io.modelcontextprotocol/protocolVersion"); version != "" {
		r.Header.Set("MCP-Protocol-Version", version)
		r.Header.Set("Mcp-Method", method)
		r.Header.Set("Mcp-Name", firstString(params, "uri"))
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var reply map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("%s: invalid reply %d %s", method, w.Code, w.Body.String())
	}
	return reply
}

func TestRootConnectorMountsChildAppTools(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "mount-owner", DefaultTimeout: 50 * time.Millisecond})
	t.Cleanup(func() { s.Close() })
	parent := Agent{AgentID: "shell:dom", Kind: "virtual_shell", Status: "online", Meta: map[string]any{"approved": true,
		"mcp_agents": []any{map[string]any{"ref": "dombrowser", "enabled": true, "name": "dombrowser", "transport": "streamable-http"}}}}
	s.mu.Lock()
	s.agents[parent.AgentID] = &parent
	if s.localExecutors == nil {
		s.localExecutors = map[string]map[string]string{}
	}
	s.localExecutors[parent.AgentID] = map[string]string{"server_id": "dom"}
	s.nodeRuntime = appMountReader{}
	s.mu.Unlock()
	s.UpdateLocalChildCatalog("dom", []map[string]any{mapValue(sliceValue(parent.Meta["mcp_agents"])[0])})
	defaultTools := sliceValue(mapValue(rootRPCProfile(t, s, "tools/list", map[string]any{}, nil)["result"])["tools"])
	for _, item := range defaultTools {
		if firstString(mapValue(item), "name") == "browser_open" {
			t.Fatal("child App mounted without profile opt-in")
		}
	}
	selection := []string{"mcp:shell:dom:dombrowser/browser_open"}
	for _, tc := range []struct {
		name         string
		profile      AccessProfile
		wantOpen     bool
		unknownScope bool
	}{
		{"scoped", AccessProfile{AccessMode: accessModeFull, AllowedTargets: []string{"mcp:shell:dom:dombrowser"}, AllowedTools: []string{"browser_open"}, RootTools: &selection}, true, false},
		{"target denied", AccessProfile{AccessMode: accessModeFull, AllowedTargets: []string{"mcp:shell:other:dombrowser"}, AllowedTools: []string{"*"}, RootTools: &selection}, false, false},
		{"tool denied", AccessProfile{AccessMode: accessModeFull, AllowedTargets: []string{"*"}, AllowedTools: []string{"browser_action"}, RootTools: &selection}, false, false},
		{"read only", AccessProfile{AccessMode: accessModeReadonly, AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}, RootTools: &selection}, false, false},
		{"unknown scope", AccessProfile{AccessMode: accessModeFull, AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}, RootTools: &selection}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := requestWithAccessProfile(httptest.NewRequest(http.MethodPost, "/mcp", nil), tc.profile)
			if tc.unknownScope {
				r = requestWithAuthClaims(r, map[string]any{"scope": "unknown"})
			}
			plan, _ := s.appMountsForRequest(r, true)
			if got := plan.ToolChild["browser_open"] != ""; got != tc.wantOpen || plan.ToolChild["browser_action"] != "" {
				t.Fatalf("unexpected mounted tools: %v", plan.ToolChild)
			}
		})
	}

	listed := sliceValue(mapValue(rootRPC(t, s, "tools/list", map[string]any{})["result"])["tools"])
	found := map[string]bool{}
	for _, item := range listed {
		found[firstString(mapValue(item), "name")] = true
	}
	if !found["browser_open"] || !found["browser_action"] || found["browser_click"] || !found["exec"] {
		t.Fatalf("root tools/list mounts wrong: %v", found)
	}
	resources := sliceValue(mapValue(rootRPC(t, s, "resources/list", map[string]any{})["result"])["resources"])
	hasView := false
	for _, item := range resources {
		hasView = hasView || firstString(mapValue(item), "uri") == "ui://dom-mirror/browser-v1.html"
	}
	if !hasView {
		t.Fatalf("root resources/list lacks the mounted view: %v", resources)
	}

	rootRPC(t, s, "tools/call", map[string]any{"name": "browser_action", "arguments": map[string]any{"session_id": "s1", "action": "close"}})
	// Complete an actual mounted resources/read through the executor queue.
	// An older child only returns contents; the root must add the new protocol envelope.
	const uri = "ui://dom-mirror/browser-v1.html"
	const html = "<!doctype html><p>view</p>"
	s.cfg.DefaultTimeout = 5 * time.Second
	done := make(chan map[string]any, 1)
	go func() {
		done <- rootRPC(t, s, "resources/read", map[string]any{
			"uri": uri,
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
				"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "mount-test", "version": "1"},
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
		})
	}()
	var id string
	deadline := time.Now().Add(3 * time.Second)
	for id == "" && time.Now().Before(deadline) {
		s.mu.Lock()
		for jobID, job := range s.shellJobs {
			if job.ToolName == "mcp_request" {
				id = jobID
			}
		}
		s.mu.Unlock()
		if id == "" {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if id == "" {
		t.Fatal("mounted resources/read did not reach executor")
	}
	finishChildSchema(t, s, id, map[string]any{
		"content": []any{map[string]any{"type": "text", "text": "Child MCP request completed"}},
		"structuredContent": map[string]any{
			"ref": "dombrowser", "method": "resources/read",
			"result": map[string]any{"contents": []any{map[string]any{
				"uri": uri, "mimeType": "text/html;profile=mcp-app", "text": html,
				"_meta": map[string]any{"ui": map[string]any{"prefersBorder": true}},
			}}},
		},
	})
	select {
	case reply := <-done:
		if reply["error"] != nil {
			t.Fatalf("mounted resource read failed: %#v", reply)
		}
		result := mapValue(reply["result"])
		contents := sliceValue(result["contents"])
		if len(contents) != 1 {
			t.Fatalf("mounted view missing: %#v", result)
		}
		item := mapValue(contents[0])
		if item["uri"] != uri || item["text"] != html || item["mimeType"] != "text/html;profile=mcp-app" || mapValue(mapValue(item["_meta"])["ui"])["prefersBorder"] != true {
			t.Fatalf("mounted view or metadata changed: %#v", item)
		}
		if result["resultType"] != "complete" || result["ttlMs"] == nil || intFromAny(result["ttlMs"]) != 0 || result["cacheScope"] != "private" {
			t.Fatalf("mounted resource lacks the required private cache envelope: %#v", result)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("mounted resource read did not return")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tools := map[string]map[string]any{}
	for _, job := range s.shellJobs {
		tools[job.ToolName] = job.Arguments
	}
	if call := tools["mcp_call"]; call == nil || call["ref"] != "dombrowser" || call["name"] != "browser_action" {
		t.Fatalf("root tools/call was not routed to the child: %v", tools)
	}
	if read := tools["mcp_request"]; read == nil || read["method"] != "resources/read" || read["ref"] != "dombrowser" {
		t.Fatalf("root resources/read was not routed to the child: %v", tools)
	}
}
