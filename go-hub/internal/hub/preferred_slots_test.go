package hub

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPreferredSlotOnboarding(t *testing.T) {
	s, r, _ := instructionFixture(t)
	got := rootMCPResultForContractTest(t, s, r, "server/discover", map[string]any{})
	for _, text := range []string{"browser_use", "computer_use", "secrets", `discover({query:"slots"})`} {
		if !strings.Contains(firstString(got, "instructions"), text) {
			t.Fatalf("missing %s in MCP instructions", text)
		}
	}
}

func TestPreferredSlotDiscovery(t *testing.T) {
	s := newSecretTestServer(t)
	id := "shell:fixture"
	s.mu.Lock()
	s.agents[id] = &Agent{AgentID: id, Kind: "virtual_shell", Status: "online", Meta: map[string]any{"approved": true, "os": "windows", "slot_choices": "disabled,inherit,inherit"}}
	s.mu.Unlock()
	discover := func() string {
		rec := callSecretMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"discover","arguments":{"query":"slots"}}}`)
		var response struct {
			Result struct{ StructuredContent map[string]any }
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return compactJSON(response.Result.StructuredContent)
	}
	got := discover()
	if !strings.Contains(got, `"browser_use":{"state":"disabled"}`) || !strings.Contains(got, "secret_request") || strings.Contains(got, "agent-desktop") {
		t.Fatal(got)
	}
	settings := map[string]any{"defaults": map[string]any{"secrets": "disabled"}, id: map[string]any{"secrets": "windows-hello", "browser_use": "bezbrowser"}}
	if _, status := s.callHubTool("settings_set", map[string]any{"settings": map[string]any{"preferred_slots": settings}}); status != 200 {
		t.Fatal(status)
	}
	got = discover()
	if !strings.Contains(got, "human_required") || strings.Contains(got, "secret_request") || strings.Contains(got, "bezbrowser") {
		t.Fatal(got)
	}
}

func TestPreferredSlotVisibility(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	id := "shell:fixture"
	protocol := map[string]any{"state": "ready", "tools_count": 1, "slot_probe": "browser_status"}
	child := map[string]any{"ref": "bezbrowser", "enabled": true, "health": map[string]any{"protocol": protocol}}
	s.mu.Lock()
	s.agents[id] = &Agent{AgentID: id, Kind: "virtual_shell", Status: "online", Meta: map[string]any{"approved": true, "mcp_agents": []any{child}}}
	s.mu.Unlock()
	args := map[string]any{"query": "slots"}
	got := compactJSON(s.appsSDKCallForRequest(r, "discover", args))
	if !strings.Contains(got, "browser_status") || !strings.Contains(got, "protocol_ready") {
		t.Fatal(got)
	}
	denied := requestWithAccessProfile(r, AccessProfile{ID: "restricted", AccessMode: accessModeReadonly, AllowedTargets: []string{"hub", id}, AllowedTools: []string{"discover"}})
	got = compactJSON(s.appsSDKCallForRequest(denied, "discover", args))
	if strings.Contains(got, "browser_status") || strings.Contains(got, "secret_request") || strings.Contains(got, "bezbrowser") {
		t.Fatal(got)
	}
	s.mu.Lock()
	delete(protocol, "slot_probe")
	s.mu.Unlock()
	if got = compactJSON(s.appsSDKCallForRequest(r, "discover", args)); strings.Contains(got, "browser_status") {
		t.Fatal("missing tool advertised", got)
	}
	s.mu.Lock()
	protocol["state"] = "auth_required"
	s.mu.Unlock()
	if got = compactJSON(s.appsSDKCallForRequest(r, "discover", args)); !strings.Contains(got, "permission_required") || strings.Contains(got, "browser_status") {
		t.Fatal(got)
	}
}

func TestSlotPriority(t *testing.T) {
	for _, tc := range []struct{ global, machine, local, want string }{
		{"disabled", "inherit", "inherit", "disabled"},
		{"disabled", "builtin", "inherit", "builtin"},
		{"builtin", "windows-hello", "disabled", "disabled"},
		{"builtin", "inherit", "edge-autofill", "edge-autofill"},
		{"", "", "", "builtin"},
	} {
		if got := effectiveSlot("secrets", tc.global, tc.machine, tc.local); got != tc.want {
			t.Fatalf("%+v got %s", tc, got)
		}
	}
}
