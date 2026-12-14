package hub

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestDiscoverNaturalQueryMCP(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "mount-owner"})
	t.Cleanup(func() { s.Close() })
	for _, a := range []Agent{
		{AgentID: "mcp:browser", Name: "browser computer", Status: "online"},
		{AgentID: "mcp:profiles", Name: "root_tools profile", Status: "online"},
		{AgentID: "mcp:unrelated", Name: "weather forecast", Status: "online"},
		{AgentID: "mcp:hidden", Name: "browser computer root aliases", Status: "online"},
	} {
		a := a
		s.agents[a.AgentID] = &a
	}
	p := AccessProfile{ID: "fixture", Version: 1, AccessMode: accessModeFull, AllowedTargets: []string{"hub", "mcp:browser", "mcp:profiles", "mcp:unrelated"}, AllowedTools: []string{"discover", "ro"}}
	call := func(query string) string {
		t.Helper()
		result := rootRPCProfile(t, s, "tools/call", map[string]any{"name": "discover", "arguments": map[string]any{"query": query}}, &p)
		b, _ := json.Marshal(result)
		return string(b)
	}
	got := call("root_tools profile MCP discovery model probes nested browser computer root aliases")
	for _, want := range []string{"mcp:browser", "mcp:profiles"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s: %s", want, got)
		}
	}
	for _, bad := range []string{"mcp:hidden", "mcp:unrelated"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %s: %s", bad, got)
		}
	}
	if exact := call("mcp:browser"); !strings.Contains(exact, "mcp:browser") || strings.Contains(exact, "mcp:profiles") {
		t.Errorf("precise discovery changed: %s", exact)
	}
	result := rootRPCProfile(t, s, "tools/call", map[string]any{"name": "ro", "arguments": map[string]any{"code": "return mcp.discover('root_tools profile MCP discovery model probes nested browser computer root aliases');"}}, &p)
	b, _ := json.Marshal(result)
	for _, want := range []string{"mcp:browser", "mcp:profiles"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("code mode missing %s: %s", want, b)
		}
	}
	for _, bad := range []string{"mcp:hidden", "mcp:unrelated"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("code mode exposed %s: %s", bad, b)
		}
	}
	for i := 0; i < 25; i++ {
		id := fmt.Sprintf("mcp:fixture-%02d", i)
		s.agents[id] = &Agent{AgentID: id, Name: "browser fixture", Status: "online"}
		p.AllowedTargets = append(p.AllowedTargets, id)
	}
	bounded := rootRPCProfile(t, s, "tools/call", map[string]any{"name": "discover", "arguments": map[string]any{"query": "browser fixture"}}, &p)
	content := mapValue(mapValue(bounded["result"])["structuredContent"])
	if len(outputRows(content["servers"])) != 20 || content["truncated"] != true {
		t.Errorf("natural query must report truncation at 20: %v", content)
	}
}
