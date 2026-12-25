package hub

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// argv marks at the HTTP boundary: the queued job runs the rewritten argv, the
// value reaches it only through job.Env, and every view shows the caller's marks.

func jobArgv(t *testing.T, job *shellJob) []string {
	t.Helper()
	argv, ok := argvStrings(job.Arguments["argv"])
	if !ok {
		t.Fatalf("job argv is not a string list: %v", job.Arguments["argv"])
	}
	return argv
}

func jobPreview(s *Server, job *shellJob) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return shellArgumentsPreview(shellArgumentsForView(job), job.SecretValues)
}

func decodedNotes(decoded map[string]any) []string {
	raw, _ := decoded["secret_notes"].([]any)
	var out []string
	for _, item := range raw {
		out = append(out, item.(string))
	}
	return out
}

func TestSecretMarkArgvPasswordUsesEnvironment(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	argv := []any{"curl", "--data-urlencode", "password=<secret:router-admin>", "http://router.lan/login"}
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "argv": argv, "background": true})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("queue failed or leaked: %d %s", code, raw)
	}
	job := queuedMarkJob(t, s, decoded)
	want := []string{"sh", "-c", `exec 'curl' '--data-urlencode' 'password='"${GPTADMIN_MARK_1}"'' 'http://router.lan/login'`}
	if got := jobArgv(t, job); !reflect.DeepEqual(got, want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	if len(job.Env) != 1 || job.Env["GPTADMIN_MARK_1"] != markTestValue {
		t.Fatalf("env = %v", job.Env)
	}
	preview := jobPreview(s, job)
	command := adminPreview(redactSecretValues(shellDisplayCmd(job), job.SecretValues))
	if strings.Contains(preview, markTestValue) || !strings.Contains(unescapeMarks(preview), "password=<secret:router-admin>") {
		t.Fatalf("arguments preview must show the caller's argv: %s", preview)
	}
	if !strings.Contains(command, "password=<secret:router-admin>") || strings.Contains(command, markTestValue) {
		t.Fatalf("task command must show the caller's argv: %q", command)
	}
}

func TestSecretMarkArgvShellScriptUsesEnvironment(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "argv": []any{"bash", "-c", "printf '%s' <secret:router-admin>"}, "background": true})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("queue failed or leaked: %d %s", code, raw)
	}
	job := queuedMarkJob(t, s, decoded)
	if want := []string{"bash", "-c", `printf '%s' "${GPTADMIN_MARK_1}"`}; !reflect.DeepEqual(jobArgv(t, job), want) || job.Env["GPTADMIN_MARK_1"] != markTestValue {
		t.Fatalf("argv=%q env=%v", jobArgv(t, job), job.Env)
	}
}

func TestSecretMarkArgvHostBindingSeesURL(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "site-token", []string{"a.example"}, markTestValue)
	code, _, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "argv": []any{"curl", "-H", "Authorization: <secret:site-token>", "https://b.example/x"}, "background": true})
	want := "<secret:site-token> belongs to a.example, but this goes to b.example. If that is intended, pass it explicitly with secret_env"
	if code != http.StatusForbidden || !strings.Contains(unescapeMarks(raw), want) || strings.Contains(raw, markTestValue) {
		t.Fatalf("argv host binding not enforced: %d %s", code, raw)
	}
	code, _, raw = postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "argv": []any{"curl", "https://a.example/x", "<secret:site-token>"}, "background": true})
	if code != http.StatusOK {
		t.Fatalf("same site must be allowed: %d %s", code, raw)
	}
}

func TestSecretMarkEnvWholeMarkMovesToSecretEnv(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/call", map[string]any{"target": "shell:test", "tool": "shell_exec", "arguments": map[string]any{"cmd": `printf '%s' "$PASS"`, "env": map[string]any{"PASS": "<secret:router-admin>"}}, "background": true})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("queue failed or leaked: %d %s", code, raw)
	}
	job := queuedMarkJob(t, s, decoded)
	if job.Env["PASS"] != markTestValue || job.Cmd != `printf '%s' "$PASS"` {
		t.Fatalf("env=%v cmd=%q", job.Env, job.Cmd)
	}
	if preview := jobPreview(s, job); strings.Contains(preview, markTestValue) || !strings.Contains(unescapeMarks(preview), `"PASS":"<secret:router-admin>"`) {
		t.Fatalf("view must show the caller's env with the mark: %s", preview)
	}
}

func TestSecretMarkEnvLongerValueStaysTextWithNote(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/call", map[string]any{"target": "shell:test", "tool": "shell_exec", "arguments": map[string]any{"cmd": "true", "env": map[string]any{"URL": "x <secret:router-admin>"}}, "background": true})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("queue failed or leaked: %d %s", code, raw)
	}
	notes := decodedNotes(decoded)
	if len(notes) != 1 || !strings.Contains(notes[0], "in env URL was left as text") {
		t.Fatalf("secret_notes = %q", notes)
	}
	if job := queuedMarkJob(t, s, decoded); job.Env["URL"] != "x <secret:router-admin>" || len(job.Env) != 1 {
		t.Fatalf("env = %v", job.Env)
	}
}

func TestSecretMarkStdinOutsideHelperStaysTextWithNote(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	markShellBuildForTest(s, 1074)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "argv": []any{"python3", "-"}, "stdin": "print('<secret:router-admin>')", "background": true})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("queue failed or leaked: %d %s", code, raw)
	}
	want := `<secret:router-admin> in stdin was left as text. Pass it with secret_env {"PASS":"<secret:router-admin>"} and read PASS from the environment.`
	if notes := decodedNotes(decoded); !reflect.DeepEqual(notes, []string{want}) {
		t.Fatalf("secret_notes = %q", notes)
	}
	if job := queuedMarkJob(t, s, decoded); len(job.Env) != 0 {
		t.Fatalf("stdin mark must not reach the environment: %v", job.Env)
	}
}

func TestSecretMarkArgvHiddenStaysTextWithNote(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "argv": []any{"echo", "<secret:hidden>"}, "background": true})
	if code != http.StatusOK {
		t.Fatalf("queue failed: %d %s", code, raw)
	}
	if notes := decodedNotes(decoded); !reflect.DeepEqual(notes, []string{markNoteHidden()}) {
		t.Fatalf("secret_notes = %q", notes)
	}
	if job := queuedMarkJob(t, s, decoded); !reflect.DeepEqual(jobArgv(t, job), []string{"echo", "<secret:hidden>"}) || len(job.Env) != 0 {
		t.Fatalf("argv=%q env=%v", jobArgv(t, job), job.Env)
	}
}

func TestSecretMarkArgvWindowsExecutorLeavesText(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, true)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "argv": []any{"echo", "<secret:router-admin>"}, "background": true})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("queue failed: %d %s", code, raw)
	}
	job := queuedMarkJob(t, s, decoded)
	if !reflect.DeepEqual(jobArgv(t, job), []string{"echo", "<secret:router-admin>"}) || len(job.Env) != 0 {
		t.Fatalf("windows argv=%q env=%v", jobArgv(t, job), job.Env)
	}
	if notes := decodedNotes(decoded); len(notes) != 1 {
		t.Fatalf("missing windows note: %v", notes)
	}
}

// Mark names never collide with names that the caller already uses.
func TestSecretMarkArgvNameAvoidsCallerNames(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/call", map[string]any{"target": "shell:test", "tool": "shell_exec", "arguments": map[string]any{"argv": []any{"echo", "<secret:router-admin>"}, "env": map[string]any{"GPTADMIN_MARK_1": "plain"}}, "background": true})
	if code != http.StatusOK {
		t.Fatalf("queue failed: %d %s", code, raw)
	}
	job := queuedMarkJob(t, s, decoded)
	if job.Env["GPTADMIN_MARK_1"] != "plain" || job.Env["GPTADMIN_MARK_2"] != markTestValue {
		t.Fatalf("env = %v", job.Env)
	}
}

func TestSecretMarkEnvConflictWithSecretEnvRefused(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, _, raw := postMarkRelay(t, s, "/mcp-relay/call", map[string]any{"target": "shell:test", "tool": "shell_exec", "arguments": map[string]any{"cmd": "true", "env": map[string]any{"PASS": "<secret:router-admin>"}, "secret_env": map[string]any{"PASS": "<secret:router-admin>"}}, "background": true})
	if code == http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("env and secret_env with the same name must be refused: %d %s", code, raw)
	}
}

// A display that survives a restart is persisted with the job, like display_cmd.
func TestSecretMarkArgvDisplaySurvivesPersistence(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "argv": []any{"curl", "--data-urlencode", "password=<secret:router-admin>"}, "background": true})
	if code != http.StatusOK {
		t.Fatalf("queue failed: %d %s", code, raw)
	}
	job := queuedMarkJob(t, s, decoded)
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	text := unescapeMarks(string(encoded))
	if !strings.Contains(text, `"display_arguments":{"argv":["curl","--data-urlencode","password=<secret:router-admin>"]`) {
		t.Fatalf("persisted job must keep the caller's argv: %s", text)
	}
}

// markShellBuildForTest sets the ShellMCP build of the test executor, which gates stdin.
func markShellBuildForTest(s *Server, build int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.agents["shell:test"].Meta = map[string]any{"build_version": build}
}
