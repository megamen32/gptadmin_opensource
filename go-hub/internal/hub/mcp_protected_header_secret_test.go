package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMCPManageProtectedHeadersKeepAllRedactionContexts(t *testing.T) {
	for _, formContext := range []bool{false, true} {
		t.Run(fmt.Sprintf("form-context-%v", formContext), func(t *testing.T) {
			s := newSecretTestServer(t)
			s.mu.Lock()
			s.agents["shell:test"] = &Agent{AgentID: "shell:test", Kind: "virtual_shell", Status: "online", LastSeen: float64(time.Now().Unix()), Meta: map[string]any{"approved": true}}
			s.mu.Unlock()
			const ordinary = "synthetic-ordinary-header-value"
			const protected = "synthetic-protected-header-value"
			const bearer = "synthetic-protected-bare-token"
			const attached = "synthetic-attached-context-only-value"
			payload := map[string]any{"target": "control:test", "tool_name": "mcp_manage", "background": true,
				"arguments": map[string]any{"action": "upsert", "config": map[string]any{
					"ref": "protected-fixture", "url": "https://fixture.invalid/mcp",
					"headers":           map[string]any{"X-Unusual-Ordinary": ordinary},
					"protected_headers": map[string]any{"X-Unusual-Protected": protected, "authorization": "Bearer " + bearer},
				}}}
			body, _ := json.Marshal(payload)
			req := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(string(body)))
			req.Header.Set("Authorization", "Bearer ctl")
			req.Header.Set("Content-Type", "application/json")
			contextValues := []string{attached}
			if formContext {
				req = req.WithContext(context.WithValue(req.Context(), adminMCPAttachKey{}, contextValues))
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("queue fixture failed: %d %s", rec.Code, rec.Body.String())
			}
			var queued map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &queued); err != nil {
				t.Fatal(err)
			}
			contextValues[0] = "mutated-caller-context"
			s.mu.Lock()
			defer s.mu.Unlock()
			job := s.shellJobs[firstString(queued, "job_id")]
			if job == nil {
				t.Fatal("native upsert was not queued")
			}
			preview := shellArgumentsPreview(job.Arguments, job.SecretValues)
			values := []string{ordinary, protected, bearer}
			if formContext {
				values = append(values, attached)
			}
			receipt := redactSecretValues("upstream echoed "+strings.Join(values, " / "), job.SecretValues).(string)
			for _, value := range values {
				if strings.Contains(preview, value) || strings.Contains(receipt, value) {
					t.Fatal("one header or context credential escaped history/failure redaction")
				}
			}
			config := mapValue(job.Arguments["config"])
			if mapValue(config["headers"])["X-Unusual-Ordinary"] != ordinary || mapValue(config["protected_headers"])["authorization"] != "Bearer "+bearer {
				t.Fatal("presentation redaction changed authorized executor arguments")
			}
		})
	}
}
