package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Marks are tested at the HTTP boundary: a caller writes <secret:NAME> in a
// relay request, and the queued job, the response and the readback show only
// the mark while the executor receives the value through its environment.

const markTestValue = "fixture-mark-value with space"

func createMarkSecretForTest(t *testing.T, s *Server, owner, name string, scope []string, value string) SecretReference {
	t.Helper()
	_, token, err := s.secretStore.createNamedRequest(owner, name, "TEST_MARK", time.Minute, false, SecretRequestMeta{Name: name, Scope: scope, Remember: true})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := s.secretStore.ConsumeRequest(token, value)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func markShellAgentForTest(s *Server, windows bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	agent := &Agent{AgentID: "shell:test", Status: "online"}
	if windows {
		agent.Meta = map[string]any{"os": "windows"}
	}
	s.agents["shell:test"] = agent
}

// unescapeMarks undoes the JSON escaping of < and > that the hub writes.
func unescapeMarks(raw string) string {
	return strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace(raw)
}

// postMarkRelay sends a relay request and returns the status, the decoded body and the raw body.
func postMarkRelay(t *testing.T, s *Server, path string, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	encoded, _ := json.Marshal(body)
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(encoded)))
	request.Header.Set("Authorization", "Bearer ctl")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	var decoded map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &decoded)
	return response.Code, decoded, response.Body.String()
}

func queuedMarkJob(t *testing.T, s *Server, decoded map[string]any) *shellJob {
	t.Helper()
	jobID, _ := decoded["job_id"].(string)
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.shellJobs[jobID]
	if job == nil {
		t.Fatalf("no queued job in response %v", decoded)
	}
	return job
}

// A1: masked output shows the label of a uniquely named secret and never the value.
func TestSecretMarkOutputShowsLabel(t *testing.T) {
	s := newSecretTestServer(t)
	ref := createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	now := time.Now()
	alias := "gptmask_" + sha256Hex([]byte(ref.Ref))
	s.mu.Lock()
	s.shellJobs["label-job"] = &shellJob{ID: "label-job", Server: "test", ToolName: "shell_exec", Status: "completed", CreatedAt: float64(now.Unix()), DoneAt: float64(now.Unix()),
		Result: map[string]any{"stdout": "value=" + markTestValue + " old=<redacted:secret:" + alias + ">"}}
	s.mu.Unlock()
	req := httptest.NewRequest(http.MethodGet, "/mcp-relay/job/label-job", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	body := unescapeMarks(rec.Body.String())
	if strings.Contains(body, markTestValue) || strings.Contains(body, "redacted:") || !strings.Contains(body, "<secret:router-admin>") {
		t.Fatalf("expected label in readback, got HTTP %d: %s", rec.Code, body)
	}
	if strings.Count(body, "<secret:router-admin>") != 2 {
		t.Fatalf("old stored alias must render as the label too: %s", body)
	}
}

// A2: cmd marks become the environment reference; the value is in Env only.
func TestSecretMarkShellCommandUsesEnvironment(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "cmd": `printf '%s' <secret:router-admin>`, "background": true})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("queue failed or leaked: %d %s", code, raw)
	}
	job := queuedMarkJob(t, s, decoded)
	if job.Cmd != `printf '%s' "${GPTADMIN_MARK_1}"` || job.Env["GPTADMIN_MARK_1"] != markTestValue {
		t.Fatalf("cmd=%q env=%v", job.Cmd, job.Env)
	}
	if strings.Contains(job.Cmd, markTestValue) {
		t.Fatal("value placed in command text")
	}
	// The admin inventory builds "command" and "arguments_preview" from these two
	// helpers. The test store does not list queued jobs, so the helpers are checked directly.
	s.mu.Lock()
	command := adminPreview(redactSecretValues(shellDisplayCmd(job), job.SecretValues))
	preview := shellArgumentsPreview(shellArgumentsForView(job), job.SecretValues)
	s.mu.Unlock()
	if !strings.Contains(command, "<secret:router-admin>") || strings.Contains(command, markTestValue) || strings.Contains(preview, markTestValue) || !strings.Contains(unescapeMarks(preview), "<secret:router-admin>") {
		t.Fatalf("job views must show the mark only: command=%q preview=%q", command, preview)
	}
}

// A4: an unknown mark is refused with the same text whether the secret is missing or belongs to someone else.
func TestSecretMarkUnknownIsRefusedWithoutLeakingForeignSecret(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("claim:someone-else"), "foreign-box", nil, markTestValue)
	missing := `echo <secret:nope>`
	foreign := `echo <secret:foreign-box>`
	codeMissing, _, rawMissing := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "cmd": missing, "background": true})
	codeForeign, _, rawForeign := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "cmd": foreign, "background": true})
	want := "<secret:nope> is not a saved secret you can use. Find yours with secret_status or secret_request with scope."
	if codeMissing != http.StatusForbidden || !strings.Contains(unescapeMarks(rawMissing), want) {
		t.Fatalf("missing mark: %d %s", codeMissing, rawMissing)
	}
	wantForeign := strings.Replace(want, "nope", "foreign-box", 1)
	if codeForeign != http.StatusForbidden || !strings.Contains(unescapeMarks(rawForeign), wantForeign) || strings.Contains(rawForeign, "belongs") {
		t.Fatalf("foreign mark: %d %s", codeForeign, rawForeign)
	}
}

// A5: a secret scoped to a.example is not sent to b.example by a mark; explicit secret_env is not checked.
func TestSecretMarkHostBindingRefusesOtherSite(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	ref := createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "site-token", []string{"a.example"}, markTestValue)
	code, _, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "cmd": `curl -H "Authorization: <secret:site-token>" https://b.example/x`, "background": true})
	want := "<secret:site-token> belongs to a.example, but this goes to b.example. If that is intended, pass it explicitly with secret_env"
	if code != http.StatusForbidden || !strings.Contains(unescapeMarks(raw), want) || strings.Contains(raw, markTestValue) {
		t.Fatalf("host binding not enforced: %d %s", code, raw)
	}
	code, _, raw = postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "cmd": `curl https://a.example/x <secret:site-token>`, "background": true})
	if code != http.StatusOK {
		t.Fatalf("same site must be allowed: %d %s", code, raw)
	}
	code, _, raw = postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "cmd": `curl https://b.example/x "$TOKEN"`, "secret_env": map[string]string{"TOKEN": ref.Ref}, "background": true})
	if code != http.StatusOK {
		t.Fatalf("explicit secret_env must not be checked: %d %s", code, raw)
	}
}

// A6: a mark left as text in a here-document is reported in secret_notes.
func TestSecretMarkNotesReportLeftAsText(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "cmd": "cat <<EOF\n<secret:router-admin>\nEOF", "background": true})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("queue failed: %d %s", code, raw)
	}
	notes, _ := decoded["secret_notes"].([]any)
	if len(notes) != 1 || !strings.Contains(notes[0].(string), "inside a here-document was left as text") {
		t.Fatalf("secret_notes = %v", decoded["secret_notes"])
	}
	if job := queuedMarkJob(t, s, decoded); len(job.Env) != 0 {
		t.Fatal("a mark left as text must not reach the environment")
	}
}

// A2 on a Windows executor: the text stays and is reported.
func TestSecretMarkWindowsExecutorLeavesText(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, true)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "cmd": `echo <secret:router-admin>`, "background": true})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("queue failed: %d %s", code, raw)
	}
	job := queuedMarkJob(t, s, decoded)
	if job.Cmd != `echo <secret:router-admin>` || len(job.Env) != 0 {
		t.Fatalf("windows cmd=%q env=%v", job.Cmd, job.Env)
	}
	if notes, _ := decoded["secret_notes"].([]any); len(notes) != 1 {
		t.Fatalf("missing windows note: %v", decoded["secret_notes"])
	}
}

// A3: a whole-string mark in another tool's argument behaves like {"$secret"}; a mark inside longer text does not.
func TestSecretMarkToolArgumentWholeStringOnly(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	note := "use <secret:router-admin> later"
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/call", map[string]any{"target": "shell:test", "tool": "file_probe", "arguments": map[string]any{"token": "Bearer <secret:router-admin>", "note": note}, "background": true})
	if code != http.StatusOK {
		t.Fatalf("call failed: %d %s", code, raw)
	}
	job := queuedMarkJob(t, s, decoded)
	if job.Arguments["note"] != note {
		t.Fatalf("mark inside longer text was replaced: %v", job.Arguments["note"])
	}
	if job.Arguments["token"] != "Bearer "+markTestValue {
		t.Fatalf("whole-string mark was not substituted: %v", job.Arguments["token"])
	}
}

// A7: a shell result with a visible mark carries one secret_hint; a hidden-only result does not.
func TestSecretMarkHintOnVisibleShellOutput(t *testing.T) {
	s := newSecretTestServer(t)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	const foreignValue = "fixture-foreign-value"
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("claim:someone-else"), "foreign-box", nil, foreignValue)
	now := float64(time.Now().Unix())
	s.mu.Lock()
	s.shellJobs["hint-job"] = &shellJob{ID: "hint-job", Server: "test", ToolName: "shell_exec", Status: "completed", CreatedAt: now, DoneAt: now,
		Result: map[string]any{"stdout": markTestValue}}
	s.shellJobs["hidden-job"] = &shellJob{ID: "hidden-job", Server: "test", ToolName: "shell_exec", Status: "completed", CreatedAt: now, DoneAt: now,
		Result: map[string]any{"stdout": "x " + foreignValue + " y", "stderr": ""}}
	s.mu.Unlock()
	for id, want := range map[string]bool{"hint-job": true, "hidden-job": false} {
		req := httptest.NewRequest(http.MethodGet, "/mcp-relay/job/"+id, nil)
		req.Header.Set("Authorization", "Bearer ctl")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		body := rec.Body.String()
		if strings.Contains(body, markTestValue) || strings.Contains(body, foreignValue) {
			t.Fatalf("%s leaked: %s", id, body)
		}
		if got := strings.Contains(body, "secret_hint"); got != want {
			t.Fatalf("%s secret_hint present=%v want %v: %s", id, got, want, body)
		}
	}
}
