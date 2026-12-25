package hub

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// Black-box checks for finding 7: a caller that reads a job through /mcp
// tools/call or /mcp-relay/call sees the mark hint, and never the value.

func hintJobForTest(t *testing.T, s *Server, id string) {
	t.Helper()
	now := float64(time.Now().Unix())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shellJobs[id] = &shellJob{ID: id, Server: "test", ToolName: "shell_exec", Status: "completed", CreatedAt: now, DoneAt: now,
		Result: map[string]any{"stdout": markTestValue}}
}

func TestMCPToolsCallJobReadbackCarriesMarkHint(t *testing.T) {
	s := newSecretTestServer(t)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	hintJobForTest(t, s, "mcp-hint-job")
	resp := callSecretMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"job","arguments":{"id":"mcp-hint-job"}}}`)
	body := unescapeMarks(resp.Body.String())
	if resp.Code != http.StatusOK || strings.Contains(body, markTestValue) || !strings.Contains(body, "<secret:router-admin>") {
		t.Fatalf("readback must show the mark only: %d %s", resp.Code, body)
	}
	if strings.Count(body, secretMarkHint) != 1 || !strings.Contains(body, `"structuredContent"`) || !strings.Contains(body, `"secret_hint":"`+secretMarkHint+`"`) {
		t.Fatalf("tools/call readback must carry the hint once, as secret_hint, and keep empty content empty: %s", body)
	}
}

func TestMCPRelayCallJobReadbackCarriesSecretHint(t *testing.T) {
	s := newSecretTestServer(t)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	hintJobForTest(t, s, "relay-hint-job")
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/call", map[string]any{"target": "hub", "tool": "job", "arguments": map[string]any{"id": "relay-hint-job"}})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("relay readback: %d %s", code, raw)
	}
	if decoded["secret_hint"] != secretMarkHint {
		t.Fatalf("relay readback lacks secret_hint: %s", unescapeMarks(raw))
	}
}
