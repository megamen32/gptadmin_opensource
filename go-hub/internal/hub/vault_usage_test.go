package hub

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVaultUsageDelayed(t *testing.T) {
	s := newSecretTestServer(t)
	s.cfg.AdminPassword = "synthetic"
	s.cfg.OAuthClientSecret = "synthetic-key"
	s.cfg.MCPResource = s.cfg.PublicOrigin
	s.mu.Lock()
	s.agents["shell:test"] = &Agent{AgentID: "shell:test", Status: "online"}
	s.mu.Unlock()
	w := accessProfileTestRequest(t, s, "PUT", "/admin/api/access-profiles/developer", map[string]any{"id": "developer", "name": "developer", "access_mode": "full", "approval_mode": approvalModeUnrestricted, "allowed_targets": []string{"hub", "shell:test", "shell:direct"}, "allowed_tools": []string{"secret_status", "shell_exec"}}, map[string]string{"If-Match": "*"})
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	token, _ := vaultClient(t, s, "synthetic")
	result := vaultAdmin(t, s, map[string]any{"action": "add", "visibility": "shared", "name": "synthetic", "value": "fixture-value", "confirm": true}, 200)
	ref := firstString(mapValue(sliceValue(result["items"])[0]), "secret_ref")
	post := func(path, auth, body string) string {
		r := httptest.NewRequest("POST", "https://hub.example"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+auth)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d %.150s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	raw := post("/mcp-relay/shell_exec", token, `{"target":"shell:test","cmd":"echo https://example.invalid/?password=fixture-query","secret_env":{"KEY":"synthetic","ALSO":"synthetic"},"background":true}`)
	var queued map[string]any
	json.Unmarshal([]byte(raw), &queued)
	id := firstString(queued, "job_id")
	if id == "" {
		t.Fatal("no queued job")
	}
	check := func(want string) {
		t.Helper()
		out := vaultAdmin(t, s, map[string]any{"action": "history", "ref": ref}, 200)
		events := sliceValue(out["events"])
		if len(events) != 1 || firstString(mapValue(events[0]), "outcome") != want {
			t.Fatalf("expected one %s event: %v", want, out)
		}
		b, _ := json.Marshal(out)
		for _, bad := range []string{"fixture-query", "fixture-value", token, "https://", ref, "echo "} {
			if strings.Contains(string(b), bad) {
				t.Fatal("unsafe history")
			}
		}
	}
	if out := vaultAdmin(t, s, map[string]any{"action": "history", "ref": ref}, 200); len(sliceValue(out["events"])) != 0 {
		t.Fatal("queued request is not a use")
	}
	poll := httptest.NewRequest("GET", "https://hub.example/queue/test?timeout=1&durable_accept=1&receipt_redaction=1&protected_output=1", nil)
	poll.Header.Set("Authorization", "Bearer shell")
	pw := httptest.NewRecorder()
	s.Handler().ServeHTTP(pw, poll)
	if pw.Code != 200 || !strings.Contains(pw.Body.String(), id) {
		t.Fatalf("dispatch failed: %d", pw.Code)
	}
	acceptFixtureJob(t, s, poll, id)
	check("running")
	post("/queue/test/result", "shell", `{"id":"`+id+`","result":{"returncode":0,"stdout":"<output withheld>","stderr":"<output withheld>"}}`)
	check("completed")
	if out := vaultAdmin(t, s, map[string]any{"action": "history", "ref": ref}, 200); firstString(out, "last_use") == "" || firstString(out, "tracking_since") == "" {
		t.Fatal("local usage missing durable last-use")
	}
}
