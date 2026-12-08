package hub

import (
	"strings"
	"testing"
)

func TestAgentMapRoutesChildCallsThroughExec(t *testing.T) {
	s, _ := codeModeFixture(t)
	defer s.Close()
	instructions, _ := mcpResult(t, s, 1, "initialize", `{}`)["instructions"].(string)
	for _, want := range []string{
		"Use authorized exec for child tool calls, including read-like calls",
		"return await mcp.call(childTarget,tool,args)",
		"Never use raw mcp_call in ro",
	} {
		if !strings.Contains(instructions, want) {
			t.Errorf("initialize instructions missing %q", want)
		}
	}
}

func TestFreshAgentChildLookup(t *testing.T) {
	row := map[string]any{"server_id": "mcp:shell:node:userio", "name": "Messages", "status": "online", "meta": map[string]any{"parent_server_id": "shell:node", "child_ref": "opaque-child-ref", "public_mcp_endpoint": "https://example.test/server/messages/mcp", "public_mcp_auth": map[string]any{"oauth": true}, "health": map[string]any{"process": map[string]any{"state": "stopped"}, "protocol": map[string]any{"state": "unknown", "last_error": "handshake failed"}}}}
	raw := map[string]any{"servers": []map[string]any{row}, "mesh": map[string]any{"nodes": 12}}
	result := compactDiscovery(raw, map[string]any{"query": "opaque-child-ref"})
	rows := outputRows(result["servers"])
	if len(rows) != 1 {
		t.Fatalf("missing child: %v", result)
	}
	child := mapValue(rows[0])
	if result["mesh"] != nil || child["auth_type"] != "OAuth" || child["ref"] != "opaque-child-ref" || child["last_error"] != "handshake failed" || !strings.Contains(compactJSON(child["next_action"]), "opaque-child-ref") {
		t.Fatal(child)
	}
	if len(agentMap) > 1600 || !strings.Contains(agentMap, "SKILL.md") {
		t.Fatal("root onboarding budget or skill route")
	}
}

func TestAgentMapJSLookupAndSearchUseChildRef(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	parent := Agent{AgentID: "shell:fixture", Name: "Fixture", Status: "online", Kind: "virtual_shell", Meta: map[string]any{"approved": true, "mcp_agents": []any{map[string]any{"ref": "opaque-child-ref", "name": "Mailbox", "enabled": true}}}}
	s.mu.Lock()
	s.agents[parent.AgentID] = &parent
	s.mu.Unlock()
	found, status := codeModeRun(t, s, r, map[string]any{"code": `const d=await mcp.discover("Mailbox");return d.servers.map(s=>s.ref)`})
	if status != 200 || !strings.Contains(compactJSON(found["result"]), "opaque-child-ref") {
		t.Fatal(found)
	}
	result := s.searchToolsForRequest(r, map[string]any{"query": "Mailbox"})
	if !strings.Contains(compactJSON(result["matching_servers"]), "opaque-child-ref") {
		t.Fatalf("registered child lost during tool search: %v", result)
	}
	result = mapValue(s.appsSDKCallForRequest(r, "discover", map[string]any{"query": "Mailbox", "client": "claude", "detail": "full"}))
	rows := outputRows(result["servers"])
	if result["mesh"] != nil || len(rows) != 1 || !strings.Contains(firstString(mapValue(rows[0]), "connect_hint"), "Claude") {
		t.Fatal(result)
	}
}
