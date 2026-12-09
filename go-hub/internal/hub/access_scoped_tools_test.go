package hub

import (
	"net/http/httptest"
	"testing"
)

func TestScopedAllowedTools(t *testing.T) {
	profile := AccessProfile{ID: "test", Version: 1, AccessMode: "full", AllowedTargets: []string{"hub", "shell:a", "shell:b", "file:a", "mcp:shell:a:child"}, AllowedTools: []string{"discover", "hub/search", "shell:a/system_inspect", "file:a/read_file", "mcp:shell:a:child/*"}}
	r := requestWithAccessProfile(httptest.NewRequest("GET", "/", nil), profile)
	for _, tc := range []struct {
		target, tool string
		want         bool
	}{
		{"hub", "discover", true}, {"hub", "search", true}, {"shell:a", "system_inspect", true},
		{"shell:b", "system_inspect", false}, {"file:a", "read_file", true}, {"shell:a", "read_file", false},
		{"mcp:shell:a:child", "future_tool", true}, {"mcp:shell:a:other", "future_tool", false},
		{"hub", "system_inspect", false},
	} {
		if got := authorizeToolCall(r, tc.target, tc.tool) == nil; got != tc.want {
			t.Errorf("%s/%s: got %v want %v", tc.target, tc.tool, got, tc.want)
		}
	}
	if authorizeFacadeCall(r, "search", nil) != nil {
		t.Error("hub scoped facade denied")
	}
	defs := []map[string]any{{"name": "system_inspect"}, {"name": "read_file"}}
	if got := toolsForRequest(r, "shell:a", defs); len(got) != 1 || firstString(got[0], "name") != "system_inspect" {
		t.Fatalf("catalog leak: %v", got)
	}
	profile.ToolRules = []AccessToolRule{{Target: "shell:a", Tool: "system_inspect", Actions: []string{"summary"}}}
	r = requestWithAccessProfile(r, profile)
	if authorizeToolAction(r, "shell:a", "system_inspect", map[string]any{"action": "other"}) == nil {
		t.Error("action restriction bypassed")
	}
	if authorizeToolCall(r, "mcp:shell:a:child", "future_tool") == nil {
		t.Error("tool rules bypassed")
	}
	profile.ToolRules = nil
	profile.AccessMode = "readonly"
	profile.AllowedTools = append(profile.AllowedTools, "shell:a/shell_exec")
	r = requestWithAccessProfile(r, profile)
	if authorizeToolCall(r, "shell:a", "shell_exec") == nil {
		t.Error("readonly ceiling bypassed")
	}
}
