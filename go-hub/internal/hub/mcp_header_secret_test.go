package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMCPManageLiteralHeadersAreRedactedFromTaskHistory(t *testing.T) {
	s := newSecretTestServer(t)
	s.mu.Lock()
	s.agents["shell:test"] = &Agent{AgentID: "shell:test", Status: "online"}
	s.mu.Unlock()
	const token = "synthetic-header-file-token"
	const apiKey = "synthetic-header-file-api-key"
	payload := map[string]any{"target": "control:test", "tool_name": "mcp_manage", "background": true,
		"arguments": map[string]any{"action": "upsert", "config": map[string]any{
			"ref": "private-fixture", "url": "https://fixture.invalid/mcp",
			"headers": map[string]any{"Authorization": "Bearer " + token, "X-API-Key": apiKey},
		}}}
	body, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer ctl")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("fixture request failed: %d %s", rec.Code, rec.Body.String())
	}
	var queued map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &queued); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.shellJobs[firstString(queued, "job_id")]
	if job == nil {
		t.Fatalf("expected a native queued job: %s", rec.Body.String())
	}
	preview := shellArgumentsPreview(job.Arguments, job.SecretValues)
	if strings.Contains(preview, token) || strings.Contains(preview, apiKey) {
		t.Fatal("literal child headers leaked into the admin task preview")
	}
	headers := mapValue(mapValue(job.Arguments["config"])["headers"])
	if headers["Authorization"] != "Bearer "+token || headers["X-API-Key"] != apiKey {
		t.Fatal("queued executor arguments were changed by presentation redaction")
	}
	receipt := redactSecretValues("upstream echoed "+token+" / "+apiKey, job.SecretValues).(string)
	if strings.Contains(receipt, token) || strings.Contains(receipt, apiKey) {
		t.Fatal("literal header escaped failure receipt redaction")
	}
}
