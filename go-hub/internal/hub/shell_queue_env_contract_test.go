package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOrdinaryMalformedEnvDurableRefusalContinuesQueue(t *testing.T) {
	cfg := Config{ConfigDir: t.TempDir(), CtlToken: "fixture-control"}
	s := New(cfg)
	bad := &shellJob{ID: "bad-fixture", Server: "host", ToolName: "shell_exec", Cmd: "printf fixture",
		Status: "queued", CreatedAt: nowFloat(), Env: map[string]any{"FIXTURE_FIELD": map[string]any{"marker": "fixture-value"}}}
	good := &shellJob{ID: "good-fixture", Server: "host", ToolName: "shell_exec", Cmd: "printf ordinary",
		Status: "queued", CreatedAt: nowFloat(), Env: map[string]any{"FIXTURE_GOOD": "a string"}}
	s.mu.Lock()
	for _, job := range []*shellJob{bad, good} {
		s.shellJobs[job.ID] = job
		s.shellQueues["host"] = append(s.shellQueues["host"], job.ID)
		if e := s.saveTaskStateLocked(job.ID); e != nil {
			s.mu.Unlock()
			s.Close()
			t.Fatal(e)
		}
	}
	s.mu.Unlock()
	w := httptest.NewRecorder()
	s.pollShellQueue(w, httptest.NewRequest(http.MethodGet, "/queue/host?timeout=1&protected_output=1&receipt_redaction=1", nil), "host")
	var delivered struct {
		ID  string            `json:"id"`
		Env map[string]string `json:"env"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &delivered) != nil ||
		delivered.ID != good.ID || delivered.Env["FIXTURE_GOOD"] != "a string" {
		t.Errorf("compatible row was not delivered by the same poll: status=%d id=%q body=%s", w.Code, delivered.ID, w.Body.String())
	}
	s.Close()
	reopened := New(cfg)
	defer reopened.Close()
	got, found := reopened.taskReceiptForRequest(nil, bad.ID, "full")
	failure := mapValue(got["error"])
	encoded, err := json.Marshal(got)
	if !found || firstString(got, "status") != "failed" || failure["code"] != "queue_invalid_env" ||
		failure["executed"] != false || err != nil || strings.Contains(string(encoded), "FIXTURE_FIELD") ||
		strings.Contains(string(encoded), "fixture-value") {
		t.Fatalf("durable terminal receipt missing or not redacted: found=%v category=%v", found, failure["code"])
	}
}

func TestFreshShellEnvRejectsNonStringAndUsesResolvedString(t *testing.T) {
	s := newSecretTestServer(t)
	s.mu.Lock()
	s.agents["shell:test"] = &Agent{AgentID: "shell:test", Status: "online"}
	s.mu.Unlock()
	ref := createReadySecretForTest(t, s, "FIXTURE_SECRET", "synthetic-valid-string")
	send := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp-relay/shell_exec", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer ctl")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}
	bad := send(`{"target":"shell:test","cmd":"printf fixture","background":true,"env":{"FIXTURE_FIELD":{"fixture":"synthetic-shape"}}}`)
	s.mu.Lock()
	firstCount := len(s.shellQueues["test"])
	s.mu.Unlock()
	if firstCount != 0 || !strings.Contains(bad.Body.String(), "environment values must be strings") ||
		strings.Contains(bad.Body.String(), "FIXTURE_FIELD") || strings.Contains(bad.Body.String(), "synthetic-shape") {
		t.Errorf("fresh invalid env did not fail before queueing: HTTP %d, rows %d", bad.Code, firstCount)
	}
	good := send(`{"target":"shell:test","cmd":"printf fixture","background":true,"secret_env":{"FIXTURE_SECRET":"` + ref.Ref + `"}}`)
	var body map[string]any
	if good.Code != http.StatusOK || json.Unmarshal(good.Body.Bytes(), &body) != nil || firstString(body, "job_id") == "" {
		t.Fatalf("trusted secret could not be resolved before env validation: HTTP %d", good.Code)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if job := s.shellJobs[firstString(body, "job_id")]; job == nil || job.Env["FIXTURE_SECRET"] != "synthetic-valid-string" {
		t.Fatal("expected a resolved string in the authenticated shell job")
	}
}

func TestDurableInvalidEnvRejectionChecksExactQueuedOffer(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), ShellToken: "fixture-queue"})
	defer s.Close()
	type example struct {
		id, server, status string
		bad                bool
		want               int
	}
	cases := []example{
		{"invalid-fixture", "host", "queued", true, 200},
		{"accepted-fixture", "host", "running", true, 409},
		{"healthy-fixture", "host", "queued", false, 409},
		{"other-fixture", "other", "queued", true, 403},
	}
	for _, tc := range cases {
		if _, err := s.reserveDurableTaskRequest("key-"+tc.id, "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.Lock()
	for _, tc := range cases {
		var value any = "good"
		if tc.bad {
			value = map[string]any{"fixture": "content"}
		}
		job := &shellJob{ID: tc.id, Server: tc.server, ToolName: "shell_exec", Cmd: "printf synthetic",
			Env: map[string]any{"FIXTURE_FIELD": value}, RequestKey: "key-" + tc.id,
			Status: tc.status, CreatedAt: nowFloat()}
		if tc.status == "running" {
			job.StartedAt = nowFloat()
		}
		s.shellJobs[job.ID] = job
		if tc.status == "queued" {
			s.shellQueues[tc.server] = append(s.shellQueues[tc.server], job.ID)
		}
		if e := s.saveTaskStateLocked(job.ID); e != nil {
			s.mu.Unlock()
			t.Fatal(e)
		}
	}
	s.mu.Unlock()
	post := func(id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/queue/host/reject-invalid-env", strings.NewReader(`{"id":"`+id+`"}`))
		req.Header.Set("Authorization", "Bearer fixture-queue")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}
	// A queued keyed job can already be offered; poll must not guess it
	// was never received by the executor.
	w := httptest.NewRecorder()
	s.pollShellQueue(w, httptest.NewRequest(http.MethodGet, "/queue/host?timeout=1&durable_accept=1&protected_output=1&receipt_redaction=1", nil), "host")
	s.mu.Lock()
	stillQueued := s.shellJobs[cases[0].id].Status == "queued"
	s.mu.Unlock()
	if !stillQueued {
		t.Fatalf("poll guessed failed disposition for an unaccepted keyed offer: HTTP %d", w.Code)
	}
	for _, tc := range cases {
		if got := post(tc.id).Code; got != tc.want {
			t.Errorf("%s rejection HTTP %d, want %d", tc.id, got, tc.want)
		}
	}
	if post(cases[0].id).Code != 200 {
		t.Fatal("terminal rejection receipt is not repeatable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tc := range cases {
		job := s.shellJobs[tc.id]
		if tc.want == 200 {
			if job.Status != "failed" || mapValue(job.Error)["code"] != "queue_invalid_env" || mapValue(job.Error)["executed"] != false {
				t.Fatal("verified keyed refusal did not persist its terminal category")
			}
		} else if job.Status != tc.status {
			t.Fatalf("another job's disposition changed: %s", tc.id)
		}
	}
}
