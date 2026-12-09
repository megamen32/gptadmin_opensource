package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// These exercise the real handler and persisted configuration, not a ChatGPT
// client. Executable restart and live child-MCP probes are separate evidence.
func executeReliabilityRPC(t *testing.T, s *Server, method string, params map[string]any) map[string]any {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer ctl")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var result map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("MCP response status=%d body=%s", w.Code, w.Body.String())
	}
	return result
}

func executeReliabilityCall(t *testing.T, s *Server, name string, args map[string]any) map[string]any {
	t.Helper()
	return executeReliabilityRPC(t, s, "tools/call", map[string]any{"name": name, "arguments": args})
}

func TestExecuteReferenceLifecycleRecovery(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "ctl"})
	defer s.Close()
	// The direct execute facade is no longer public. The refusal is explicit
	// and points at the surviving routes instead of pretending to run.
	response := executeReliabilityCall(t, s, "execute", map[string]any{"target": "hub", "tool": "settings_schema", "args": map[string]any{}})
	refusal := mapValue(mapValue(response["result"])["structuredContent"])
	if response["error"] != nil || firstString(mapValue(refusal["error"]), "code") != "execute_facade_retired" {
		t.Fatalf("retired facade did not refuse with migration guidance: %v", response)
	}
	// The same safe call still runs through the surviving container.
	response = executeReliabilityCall(t, s, "exec", map[string]any{"code": "return await mcp.call('hub','settings_schema',{});"})
	payload := mapValue(mapValue(response["result"])["structuredContent"])
	if response["error"] != nil || firstString(payload, "status") != "completed" {
		t.Fatalf("safe call unusable after the facade retirement: %v", response)
	}
	response = executeReliabilityCall(t, s, "code_exec", map[string]any{"code": "return 42;"})
	if firstString(mapValue(mapValue(response["result"])["structuredContent"]), "error") == "" {
		t.Fatalf("code_exec did not return migration guidance: %v", response)
	}
	// One task id can own a shell record and a relay receipt at the same time.
	// Cancel has to finalise both, otherwise the node keeps counting the
	// receipt as unfinished work and the drain can never become ready.
	const shared = "shared-reference-task"
	s.mu.Lock()
	s.shellJobs[shared] = &shellJob{ID: shared, Server: "reference-host", Status: "running", ToolName: "shell_exec"}
	s.relayJobs[shared] = &relayJob{ID: shared, AgentID: "mcp:shell:reference-host:fixture", Status: "running", Method: childSchemaMethod}
	s.cancelTaskLocked(shared)
	cancelledShell, cancelledRelay := s.shellJobs[shared].Status, s.relayJobs[shared].Status
	s.mu.Unlock()
	if !taskTerminal(cancelledShell) || !taskTerminal(cancelledRelay) {
		t.Fatalf("cancel left a shared task record running: shell=%s relay=%s", cancelledShell, cancelledRelay)
	}
	// A receipt whose owner is gone heals itself instead of waiting forever.
	const orphan = "orphaned-reference-receipt"
	s.mu.Lock()
	s.relayJobs[orphan] = &relayJob{ID: orphan, AgentID: "mcp:shell:reference-host:fixture", Status: "running", Method: childSchemaMethod, CreatedAt: nowFloat() - 7200}
	repaired := s.reconcileSharedTaskRecordsLocked()
	orphanStatus := s.relayJobs[orphan].Status
	s.mu.Unlock()
	if len(repaired) == 0 || !taskTerminal(orphanStatus) {
		t.Fatalf("orphaned receipt did not heal: repaired=%v status=%s", repaired, orphanStatus)
	}
}

func TestExecuteExportStableWithLargeInventoryAndReconnect(t *testing.T) {
	s, _, _ := instructionFixture(t)
	defer func() { _ = s.Close() }()
	catalog := func() any {
		response := executeReliabilityRPC(t, s, "tools/list", map[string]any{})
		if response["error"] != nil {
			t.Fatalf("tools/list failed: %v", response)
		}
		tools := outputRows(mapValue(response["result"])["tools"])
		var names []string
		for _, row := range tools {
			names = append(names, firstString(mapValue(row), "name"))
		}
		// The compat catalog mode is the default: it publishes the routing
		// primitives, the working code mode and the published task reader.
		// The modern mode publishes the code-mode catalog instead.
		if !reflect.DeepEqual(names, []string{"discover", "search", "schema", "exec", "ro", "job", "expand", "secret_request", "file_share", "fleet_transfer"}) {
			t.Fatalf("routing catalog changed: %v", names)
		}
		return tools
	}
	baseline := catalog()
	// Real inventory transformation, with repeated child names on many hosts.
	// These inventory fixtures do not pretend to execute upstream MCP tools.
	for i := 0; i < 80; i++ {
		id := fmt.Sprintf("shell:fixture-%03d", i)
		s.agents[id] = &Agent{AgentID: id, Name: id, Kind: "virtual_shell", Status: "online", LastSeen: nowFloat(), Meta: map[string]any{
			"approved": true, "diagnostics": strings.Repeat("inventory diagnostic ", 200),
			"mcp_agents": []any{
				map[string]any{"ref": "Browser", "enabled": true, "transport": "streamable-http"},
				map[string]any{"ref": "Memory", "enabled": true, "transport": "stdio"},
			},
		}}
	}
	if err := s.saveRegistryStateLocked(); err != nil {
		t.Fatal(err)
	}
	for stage := 0; stage < 2; stage++ {
		if stage == 1 {
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = New(s.cfg)
		}
		// A new initialize request represents a fresh client connection; it
		// cannot change the facade schema based on cached inventory or order.
		init := executeReliabilityRPC(t, s, "initialize", map[string]any{"protocolVersion": "2025-11-25"})
		if init["error"] != nil || mapValue(init["result"])["protocolVersion"] != "2025-11-25" {
			t.Fatalf("reinitialize failed: %v", init)
		}
		if !reflect.DeepEqual(catalog(), baseline) {
			t.Fatal("inventory/reinitialize/restart changed public tool schemas")
		}
		compact := executeReliabilityCall(t, s, "discover", map[string]any{"detail": "compact", "query": "fixture-079"})
		view := mapValue(mapValue(compact["result"])["structuredContent"])
		rows := outputRows(view["servers"])
		if compact["error"] != nil || len(rows) < 3 || view["mesh"] != nil {
			t.Fatalf("compact discovery lost shell/children: %v", compact)
		}
		for _, row := range rows {
			if mapValue(row)["meta"] != nil || mapValue(row)["capabilities"] != nil {
				t.Fatal("compact discovery leaked inventory diagnostics")
			}
		}
		schema := executeReliabilityCall(t, s, "schema", map[string]any{"target": "hub", "tool": "status", "detail": "compact"})
		selected := mapValue(mapValue(schema["result"])["structuredContent"])
		definitions := outputRows(mapValue(selected["response"])["tools"])
		if len(definitions) != 1 || firstString(mapValue(definitions[0]), "name") != "status" || mapValue(definitions[0])["inputSchema"] == nil || firstString(selected, "context") == "" {
			t.Fatalf("exact compact shell schema not callable: %v", schema)
		}
		// Use a real safe Hub operation; never fake a child execution result.
		execution := executeReliabilityCall(t, s, "exec", map[string]any{"code": "return await mcp.call('hub','status',{});", "context": firstString(mapValue(mapValue(schema["result"])["structuredContent"]), "context")})
		payload := mapValue(mapValue(execution["result"])["structuredContent"])
		if execution["error"] != nil || mapValue(payload["result"])["ok"] != true {
			t.Fatalf("execute unusable after discovery/reconnect: %v", execution)
		}
	}
}

func TestExecuteUnavailableReferenceDoesNotWeakenGates(t *testing.T) {
	s, r, _ := instructionFixture(t)
	defer s.Close()
	// The non-MCP facade gets the same non-execution/recovery contract.
	direct := mapValue(s.appsSDKCallForRequest(r, "execute", map[string]any{"ref": "op_gone"}))
	if direct["status"] != "failed" || firstString(mapValue(direct["error"]), "code") != "schema_reference_unavailable" {
		t.Fatalf("direct facade lost reference recovery: %v", direct)
	}
	// An explicit new call still needs the normal current instruction context.
	blocked := executeReliabilityCall(t, s, "exec", map[string]any{"code": "return 42;"})
	payload := mapValue(mapValue(blocked["result"])["structuredContent"])
	if payload["executed"] != false || firstString(mapValue(payload["error"]), "code") != "instructions_required" {
		t.Fatalf("reference recovery bypassed instruction gate: %v", blocked)
	}
	for _, req := range []*http.Request{
		requestWithAuthClaims(r, map[string]any{"scope": "gptadmin.read"}),
		requestWithAccessProfile(r, AccessProfile{ID: "restricted", AccessMode: "full", AllowedTargets: []string{"hub"}, AllowedTools: []string{"discover", "schema"}}),
	} {
		for _, tool := range compactFacadeTools(req, false) {
			if firstString(tool, "name") == "exec" {
				t.Fatal("restricted profile/read-only caller gained Execute")
			}
		}
		if authorizeFacadeCall(req, "exec", map[string]any{"code": "return 1;"}) == nil {
			t.Fatal("restricted caller gained execution")
		}
	}
}
