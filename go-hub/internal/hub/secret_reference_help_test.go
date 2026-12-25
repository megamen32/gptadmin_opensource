package hub

import (
	"net/http"
	"strings"
	"testing"
)

// Seen with cheap agents on real work: a bare "secret not found" stopped them,
// and asking whether a secret exists left an empty form waiting for a human.

func TestUnknownExplicitSecretReferenceSaysWhatToDo(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	for name, body := range map[string]map[string]any{
		"/mcp-relay/shell_exec": {"target": "shell:test", "cmd": "true", "secret_env": map[string]any{"PASS": "typed-literal-value"}},
		"/mcp-relay/call": {"target": "shell:test", "tool": "file_probe",
			"arguments": map[string]any{"token": map[string]any{"$secret": "typed-literal-value"}}},
	} {
		code, _, raw := postMarkRelay(t, s, name, body)
		if code != http.StatusForbidden || !strings.Contains(raw, "secret not found") || !strings.Contains(raw, "secret_status") {
			t.Fatalf("%s: refusal must point to secret_status: %d %s", name, code, raw)
		}
		if strings.Contains(raw, "typed-literal-value") {
			t.Fatalf("%s: the reference may be a real password typed by mistake, do not repeat it: %s", name, raw)
		}
	}
}

func TestPendingSecretRequestSaysNothingIsSaved(t *testing.T) {
	s := newSecretTestServer(t)
	_, body := generateCall(t, s, `{"name":"server-admin"}`)
	if !strings.Contains(body, `"found":false`) || !strings.Contains(body, "secret_status") {
		t.Fatalf("pending answer must say that nothing is saved and how to only check: %s", body)
	}
}
