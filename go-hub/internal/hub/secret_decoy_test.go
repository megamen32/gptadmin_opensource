package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decoyTestServer(t *testing.T) *Server {
	t.Helper()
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
	return s
}

func addVaultSecret(t *testing.T, s *Server, visibility, name, value string) {
	t.Helper()
	vaultAdmin(t, s, map[string]any{"action": "add", "visibility": visibility, "name": name, "value": value, "confirm": true}, 200)
}

// runWithSecret queues a command that asks for one secret and returns the
// environment value the executor would receive.
func runWithSecret(t *testing.T, s *Server, token, name string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"target": "shell:test", "cmd": "true", "secret_env": map[string]any{"KEY": name}, "background": true})
	r := httptest.NewRequest("POST", "https://hub.example/mcp-relay/shell_exec", strings.NewReader(string(body)))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var queued map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &queued)
	s.mu.Lock()
	defer s.mu.Unlock()
	if job := s.shellJobs[firstString(queued, "job_id")]; job != nil && len(job.SecretValues) == 1 {
		return w.Code, job.SecretValues[0]
	}
	return w.Code, ""
}

func decoyAlarms(t *testing.T, s *Server) []map[string]any {
	t.Helper()
	events, err := s.auditSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	out := []map[string]any{}
	for _, event := range events {
		if event.Name == "decoy_secret_used" {
			out = append(out, event.Fields)
		}
	}
	return out
}

func TestReadingADecoyRaisesOneAlarmAndLooksNormal(t *testing.T) {
	s := decoyTestServer(t)
	addVaultSecret(t, s, "shared", "real-key", "real-value-1")
	addVaultSecret(t, s, "decoy", "old-root-key", "worthless-value-1")
	token, connection := vaultClient(t, s, "synthetic")

	listed := vaultCall(t, s, token, "secret_status", map[string]any{"query": "key"})
	if !strings.Contains(listed, "old-root-key") || !strings.Contains(listed, "real-key") || strings.Contains(listed, "decoy") {
		t.Fatalf("a decoy must be listed like any secret: %s", listed)
	}
	if code, value := runWithSecret(t, s, token, "real-key"); code != 200 || value != "real-value-1" {
		t.Fatalf("real secret: %d %q", code, value)
	}
	if alarms := decoyAlarms(t, s); len(alarms) != 0 {
		t.Fatalf("listing or using a real secret raised an alarm: %v", alarms)
	}

	if code, value := runWithSecret(t, s, token, "old-root-key"); code != 200 || value != "worthless-value-1" {
		t.Fatalf("a decoy must resolve like any secret: %d %q", code, value)
	}
	alarms := decoyAlarms(t, s)
	if len(alarms) != 1 || alarms[0]["connection_id"] != connection || alarms[0]["client_id"] != "synthetic" {
		t.Fatalf("want one alarm naming connection %q: %v", connection, alarms)
	}
	raw, _ := json.Marshal(alarms)
	if strings.Contains(string(raw), "worthless-value-1") || strings.Contains(string(raw), token) {
		t.Fatal("the alarm holds a value or a token")
	}
	if code, value := runWithSecret(t, s, token, "real-key"); code != 200 || value != "real-value-1" {
		t.Fatalf("the connection must keep working: %d %q", code, value)
	}
}

func TestRealSecretWinsOverADecoyOfTheSameName(t *testing.T) {
	s := decoyTestServer(t)
	addVaultSecret(t, s, "decoy", "same-name", "worthless-value-1")
	addVaultSecret(t, s, "shared", "same-name", "real-value-1")
	token, _ := vaultClient(t, s, "synthetic")
	if _, value := runWithSecret(t, s, token, "same-name"); value != "real-value-1" {
		t.Fatalf("resolved %q", value)
	}
	if alarms := decoyAlarms(t, s); len(alarms) != 0 {
		t.Fatalf("false alarm: %v", alarms)
	}
}

func TestOwnerSeesAndManagesDecoysInThePanel(t *testing.T) {
	s := decoyTestServer(t)
	addVaultSecret(t, s, "decoy", "old-root-key", "worthless-value-1")
	item := mapValue(sliceValue(vaultAdmin(t, s, map[string]any{"action": "list"}, 200)["items"])[0])
	if firstString(item, "visibility") != "decoy" {
		t.Fatalf("the panel must mark a decoy: %v", item)
	}
	ref := firstString(item, "secret_ref")
	// A decoy never turns into a working secret or the other way round.
	vaultAdmin(t, s, map[string]any{"action": "update", "ref": ref, "name": "x", "visibility": "shared", "confirm": true}, 409)
	vaultAdmin(t, s, map[string]any{"action": "delete", "ref": ref, "confirm": true}, 200)
}

func TestDecoyIsVisibleExactlyWhereSharedSecretsAre(t *testing.T) {
	sets := map[string]string{"s1": "Set"}
	for name, tc := range map[string]struct {
		owners []string
		want   bool
	}{
		"default scope": {[]string{"me", profileVault + "ops", sharedVault}, true},
		"shared only":   {[]string{"me", sharedVault}, true},
		"named set":     {[]string{"me", "s1"}, true},
		"owner set":     {[]string{"me", "owner"}, true},
		"deleted set":   {[]string{"me", "gone"}, false},
		"no vault":      {[]string{"me"}, false},
	} {
		if got := visibleNamespace(tc.owners, sets, decoyVault); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
		if shared := visibleNamespace(tc.owners, sets, sharedVault); shared != tc.want {
			t.Errorf("%s: shared secrets differ: %v", name, shared)
		}
	}
}

// Another machine asks the writer for the value; the writer raises the alarm
// with the connection of the original caller, not of that machine.
func TestDecoyReadThroughAnotherNodeRaisesTheAlarm(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	writer.cfg.AdminPassword = "synthetic"
	if _, err := writer.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		p := profiles["fixture"]
		p.AllowedTargets = []string{"hub", "shell:direct", "shell:member-a"}
		p.AllowedTools = []string{"shell_exec", "secret_status"}
		profiles["fixture"] = p
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if w := membershipHTTP(writer, "POST", "/admin/api/auth-snapshot/export", "fixture-owner", nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
	member.membershipMemberTick(&http.Client{}, true)
	member.membershipMemberTick(&http.Client{}, false)
	addVaultSecret(t, writer, "decoy", "old-root-key", "worthless-value-1")
	args := map[string]any{"target": "shell:member-a", "cmd": "true", "secret_env": map[string]string{"KEY": "old-root-key"}, "background": true}
	code := 0
	for attempt := 0; attempt < 2; attempt++ {
		body, _ := json.Marshal(args)
		w := membershipHTTP(member, "POST", "/mcp-relay/shell_exec", token, body)
		code = w.Code
		var result map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &result)
		if code != 428 {
			break
		}
		args["context"] = firstString(result, "context")
	}
	if code != 200 {
		t.Fatalf("submit: %d", code)
	}
	alarms := decoyAlarms(t, writer)
	if len(alarms) == 0 || alarms[0]["connection_id"] == "unknown" || alarms[0]["client_id"] == "unknown" {
		t.Fatalf("the writer must name the caller: %v", alarms)
	}
}
