package hub

import (
	"testing"
	"time"
)

func TestPlanGenericRootToolsSelectionAndSchemas(t *testing.T) {
	children := []childAppTools{
		{ID: "mcp:shell:a:one", Tools: []map[string]any{appTool("open", uiMeta("ui://qa/view")), appTool("ordinary", nil), appTool("future", nil)}},
		{ID: "mcp:shell:b:two", Tools: []map[string]any{appTool("ordinary", nil)}},
	}
	selected := []string{"mcp:shell:a:one/ordinary", "mcp:shell:b:two/*"}
	profile := AccessProfile{RootTools: &selected}
	plan := planGenericRootTools(profile, children, nil)
	a := genericRootAlias("mcp:shell:a:one", "ordinary")
	b := genericRootAlias("mcp:shell:b:two", "ordinary")
	if a == b || len(plan.Tools) != 2 || plan.ToolTargets[a] != (genericRootTarget{"mcp:shell:a:one", "ordinary"}) || plan.ToolTargets[b] != (genericRootTarget{"mcp:shell:b:two", "ordinary"}) {
		t.Fatalf("bad scoped selection: %#v", plan)
	}
	if firstString(plan.Tools[0], "name") != a || mapValue(plan.Tools[0]["inputSchema"])["type"] != "object" {
		t.Fatalf("alias or schema lost: %#v", plan.Tools[0])
	}
	if got := planGenericRootTools(AccessProfile{}, children, nil); len(got.Tools) != 0 {
		t.Fatalf("default mounts tools: %#v", got.Tools)
	}
	selected = []string{"mcp:shell:a:one/*"}
	plan = planGenericRootTools(profile, children, map[string]bool{a: true})
	if len(plan.Tools) != 1 || plan.ToolTargets[genericRootAlias("mcp:shell:a:one", "future")].Tool != "future" {
		t.Fatalf("wildcard, app exclusion or collision failed: %#v", plan)
	}
}

func TestGenericRootToolsRespectProfileAndSource(t *testing.T) {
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
	target := "mcp:shell:dom:dombrowser"
	selection := []string{target + "/browser_plain"}
	for _, tc := range []struct {
		name    string
		profile AccessProfile
		want    bool
	}{
		{"allowed", AccessProfile{AccessMode: accessModeFull, AllowedTargets: []string{target}, AllowedTools: []string{"browser_plain"}, RootTools: &selection}, true},
		{"target denied", AccessProfile{AccessMode: accessModeFull, AllowedTargets: []string{"hub"}, AllowedTools: []string{"*"}, RootTools: &selection}, false},
		{"tool denied", AccessProfile{AccessMode: accessModeFull, AllowedTargets: []string{target}, AllowedTools: []string{"browser_action"}, RootTools: &selection}, false},
		{"readonly", AccessProfile{AccessMode: accessModeReadonly, AllowedTargets: []string{target}, AllowedTools: []string{"*"}, RootTools: &selection}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listed := rootRPCProfile(t, s, "tools/list", map[string]any{}, &tc.profile)
			found := false
			for _, entry := range sliceValue(mapValue(listed["result"])["tools"]) {
				if firstString(mapValue(entry), "name") == genericRootAlias(target, "browser_plain") {
					found = true
				}
			}
			if found != tc.want {
				t.Fatalf("got listing %#v", listed)
			}
		})
	}
	profile := AccessProfile{AccessMode: accessModeFull, AllowedTargets: []string{target}, AllowedTools: []string{"browser_plain"}, RootTools: &selection,
		ToolRules: []AccessToolRule{{Target: target, Tool: "browser_plain", Actions: []string{"read"}}}}
	alias := genericRootAlias(target, "browser_plain")
	result := rootRPCProfile(t, s, "tools/call", map[string]any{"name": alias, "arguments": map[string]any{"action": "delete"}}, &profile)
	if mapValue(result["error"])["code"] != float64(-32003) {
		t.Fatalf("action restriction bypassed: %#v", result)
	}
	rootRPCProfile(t, s, "tools/call", map[string]any{"name": alias, "arguments": map[string]any{"action": "read"}}, &profile)
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := 0
	for _, job := range s.shellJobs {
		if job.ToolName == "mcp_call" {
			calls++
			if job.Arguments["ref"] != "dombrowser" || job.Arguments["name"] != "browser_plain" {
				t.Fatalf("wrong destination: %v", job.Arguments)
			}
		}
	}
	if calls != 1 {
		t.Fatalf("expected only the authorized call, got %d", calls)
	}
}
