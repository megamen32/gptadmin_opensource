package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNativeOutcomeCheckRequiresExactOwnerAndBoundedReceipt(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	request := func(id string) *http.Request {
		return requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil), map[string]any{"client_id": "test-app", "sub": "test-app", "jti": id, "scope": "gptadmin.read gptadmin.exec"})
	}
	owner := request("original")
	denied := requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil), map[string]any{"client_id": "test-app", "sub": "test-app", "jti": "original", "scope": "gptadmin.read"})
	if result, status := s.callCodeModeTool(denied, map[string]any{"check": map[string]any{"id": "effect-fixture"}}); status != http.StatusForbidden || result["result"] != nil {
		t.Fatal("check bypassed job authorization")
	}
	s.mu.Lock()
	s.shellJobs["effect-fixture"] = &shellJob{ID: "effect-fixture", ToolName: "file_transfer", Server: "fixture", Caller: taskCallerFromRequest(owner), Status: "completed", CreatedAt: nowFloat() - 4, StartedAt: nowFloat() - 2, DoneAt: nowFloat(), Result: map[string]any{"structuredContent": map[string]any{"effect_receipt": "native_file_commit/v1", "transfer": map[string]any{"completed": true, "path": "/must-not-be-returned"}}}}
	err := s.saveTaskStateLocked("effect-fixture")
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"id": "effect-fixture", "verify_outcome": true}
	for _, tc := range []struct {
		request *http.Request
		want    string
	}{{owner, "completed"}, {request("different"), "unknown"}} {
		result := mapValue(s.appsSDKCallRawForRequest(tc.request, "job", args))
		if result["effect_outcome"] != tc.want || len(result) != 2 {
			t.Fatalf("expected only %s, got %v", tc.want, result)
		}
		checked, status := s.callCodeModeTool(tc.request, map[string]any{"check": map[string]any{"id": "effect-fixture"}})
		if status != 200 || checked["calls"] != 0 || mapValue(checked["result"])["effect_outcome"] != tc.want {
			t.Fatalf("exec check did not preserve receipt scope: %v", checked)
		}
	}
	args["ack"] = true
	if result := mapValue(s.appsSDKCallRawForRequest(owner, "job", args)); result["effect_outcome"] != "unknown" {
		t.Fatal(result)
	}
}
