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
		return requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil), map[string]any{"client_id": "test-app", "sub": "test-app", "jti": id})
	}
	owner := request("original")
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
	}
	args["ack"] = true
	if result := mapValue(s.appsSDKCallRawForRequest(owner, "job", args)); result["effect_outcome"] != "unknown" {
		t.Fatal(result)
	}
}
