package hub

import (
	"strings"
	"testing"
)

func TestCodeModeNestedFileErrorIsNotSuccess(t *testing.T) {
	inner := map[string]any{"structuredContent": map[string]any{"server": "fixture", "result": map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "line id is stale; nothing was changed"}}}}}
	status, detail := codeModeCallTerminal(map[string]any{"status": "completed"}, inner, 200)
	if status != "failed" || !strings.Contains(detail, "stale") {
		t.Fatalf("status %s detail %s", status, detail)
	}
}

func TestCodeModeNonTerminalFailureWithJobBecomesRunningHandle(t *testing.T) {
	response := map[string]any{
		"status": "failed", "job_id": "job-409",
		"error": map[string]any{"code": "nonterminal", "message": "call is still running"},
	}
	payload := codeModeCallPayload(response, 409, "mcp:shell:host:child", "long_tool")
	if !codeModeCallHasRunningHandle(response, payload, 409) {
		t.Fatalf("nonterminal HTTP 409 was not recognized as a running handle: %v", payload)
	}
	receipt := codeModeRunningReceipt(response, "mcp:shell:host:child", "long_tool")
	if receipt["status"] != "running" || firstString(receipt, "job_id") != "job-409" || firstString(receipt, "next_action") == "" {
		t.Fatalf("nonterminal receipt did not become an actionable handle: %v", receipt)
	}
}

func TestCodeModeDoesNotInspectArbitraryBusinessResult(t *testing.T) {
	inner := map[string]any{"structuredContent": map[string]any{"result": map[string]any{"error": "ordinary business field"}}}
	if failed, _ := codeModeNestedTransportFailure(inner); failed {
		t.Fatal("arbitrary business result treated as protocol failure")
	}
}
