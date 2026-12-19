package hub

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestFleetShellShortNamePublicMCP(t *testing.T) {
	const route = "shell:admin-node-88"
	host := startNamedCodeModeShellHost(t, strings.TrimPrefix(route, "shell:"), func(tool string, args map[string]any) (any, error) {
		if tool != "shell_exec" || args["stdin"] != "printf allowed" {
			return nil, fmt.Errorf("unexpected fixture request %s %v", tool, args)
		}
		return codeModeShellResult(map[string]any{"stdout": "correct-machine", "returncode": 0}), nil
	})
	s, r := host.server, codeModeHostRequest(t, host)
	other := &Agent{AgentID: "shell:another-node-880", Name: "Other", Kind: "virtual_shell", Status: "online",
		Meta: map[string]any{"server_id": "other-id", "fingerprint": "other-fingerprint", "approved": true}}
	set := func(agent *Agent) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.agents[agent.AgentID] = agent
	}
	set(other)
	run := func(t *testing.T, code string) (map[string]any, int) {
		t.Helper()
		// Use the normal MCP request budget: cold sandbox startup is not
		// part of the alias routing contract.
		return codeModeRun(t, s, r, map[string]any{"code": code})
	}
	t.Run("online exact short name through shell", func(t *testing.T) {
		body, status := run(t, "return await mcp.sh('node-88','printf allowed')")
		if status != http.StatusOK || mapValue(body["result"])["stdout"] != "correct-machine" {
			t.Fatalf("short name missed the online registered machine: %d %v", status, body)
		}
	})
	t.Run("search exposes the same alias after hostname rename", func(t *testing.T) {
		s.mu.Lock()
		s.agents[route].Name = "Renamed host"
		s.agents[route].Meta["hostname"] = "unrelated.local"
		s.mu.Unlock()
		body, status := run(t, "return await mcp.search({kind:'machine', query:'node-88'})")
		rows := outputRows(mapValue(body["result"])["machines"])
		if status != http.StatusOK || len(rows) == 0 || firstString(mapValue(rows[0]), "server_id") != route ||
			!strings.Contains(fmt.Sprint(mapValue(rows[0])["aliases"]), "node-88") {
			t.Fatalf("search did not identify exact short name: %d %v", status, body)
		}
	})
	t.Run("no fuzzy execution", func(t *testing.T) {
		before := host.agent.callCount()
		body, status := run(t, "return await mcp.sh('node-8','printf allowed')")
		if status == http.StatusOK || host.agent.callCount() != before || !strings.Contains(fmt.Sprint(body), "unknown shell server") {
			t.Fatalf("fuzzy short target executed: %d %v", status, body)
		}
	})
	t.Run("short name cannot bypass a canonical grant", func(t *testing.T) {
		denied := requestWithAccessProfile(r, AccessProfile{
			ID: "other-only", AccessMode: accessModeFull,
			AllowedTargets: []string{"hub", other.AgentID},
			AllowedTools:   []string{"exec", "shell_exec", "discover"},
		})
		before := host.agent.callCount()
		body, status := codeModeRun(t, s, denied, map[string]any{"code": "return await mcp.sh('node-88','printf allowed')"})
		if status == http.StatusOK || host.agent.callCount() != before || !strings.Contains(fmt.Sprint(body), "forbidden") {
			t.Fatalf("short name bypassed canonical target policy: %d %v", status, body)
		}
	})
	t.Run("duplicates require an explicit route", func(t *testing.T) {
		duplicate := *other
		duplicate.AgentID = "shell:another-node-88"
		set(&duplicate)
		defer func() { s.mu.Lock(); delete(s.agents, duplicate.AgentID); s.mu.Unlock() }()
		before := host.agent.callCount()
		body, status := run(t, "return await mcp.sh('node-88','printf allowed')")
		if status == http.StatusOK || host.agent.callCount() != before || !strings.Contains(fmt.Sprint(body), "ambiguous") {
			t.Fatalf("collision was not explicitly rejected: %d %v", status, body)
		}
		body, status = run(t, "return await mcp.sh('admin-node-88','printf allowed')")
		if status != http.StatusOK || mapValue(body["result"])["stdout"] != "correct-machine" {
			t.Fatalf("exact canonical route lost: %d %v", status, body)
		}
	})
}

func TestFleetShellShortNameStaleDiscoveryIsNotAuthorization(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	const route = "shell:admin-node-88"
	s.agents[route] = &Agent{AgentID: route, Name: "Old host", Kind: "virtual_shell", Status: "stale",
		Meta: map[string]any{"server_id": "stale-id", "fingerprint": "stale-fingerprint", "approved": true}}
	result, status := codeModeRun(t, s, r, map[string]any{"code": "return await mcp.search({kind:'machine', query:'node-88'})"})
	rows := outputRows(mapValue(result["result"])["machines"])
	if status != http.StatusOK || len(rows) != 1 || firstString(mapValue(rows[0]), "state") != "stale" {
		t.Fatalf("stale registration is missing from diagnostics: %d %v", status, result)
	}
	result, status = codeModeRun(t, s, r, map[string]any{"code": "return await mcp.sh('node-88','printf denied')"})
	if status == http.StatusOK || !strings.Contains(fmt.Sprint(result), "unknown shell server") {
		t.Fatalf("stale registration became an executable short target: %d %v", status, result)
	}
}
