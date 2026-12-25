package hub

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// Finding 9 at the HTTP boundary: an explicit reference written as a mark
// means the same secret as its label, and the host check of A5 does not apply.

func TestSecretMarkAsSecretEnvReferenceResolves(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	for _, mark := range []string{"<secret:router-admin>", "<redacted:secret:router-admin>"} {
		code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "cmd": `printf '%s' "$PASS"`,
			"secret_env": map[string]any{"PASS": mark}, "background": true})
		if code != http.StatusOK || strings.Contains(raw, markTestValue) {
			t.Fatalf("secret_env with %s: %d %s", mark, code, raw)
		}
		if job := queuedMarkJob(t, s, decoded); job.Env["PASS"] != markTestValue {
			t.Fatalf("secret_env with %s did not reach the environment: %v", mark, job.Env)
		}
	}
}

func TestSecretMarkAsPlaceholderReferenceResolves(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/call", map[string]any{"target": "shell:test", "tool": "file_probe",
		"arguments": map[string]any{"token": map[string]any{"$secret": "<secret:router-admin>"}}, "background": true})
	if code != http.StatusOK || strings.Contains(raw, markTestValue) {
		t.Fatalf("$secret with a mark: %d %s", code, raw)
	}
	if job := queuedMarkJob(t, s, decoded); job.Arguments["token"] != markTestValue {
		t.Fatalf("$secret with a mark was not substituted: %v", job.Arguments["token"])
	}
}

// A5 does not apply to explicit references: the URL is for another site, and
// the explicit placeholder is still passed.
func TestSecretMarkExplicitPlaceholderIsNotHostChecked(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "site-token", []string{"a.example"}, markTestValue)
	code, _, raw := postMarkRelay(t, s, "/mcp-relay/call", map[string]any{"target": "shell:test", "tool": "file_probe",
		"arguments": map[string]any{"url": "https://b.example/x", "token": map[string]any{"$secret": "<secret:site-token>"}}, "background": true})
	if code != http.StatusOK {
		t.Fatalf("explicit placeholder must not be host checked: %d %s", code, raw)
	}
}

// Pure table: a mark used as a reference, and the whole-string placeholder rules.
func TestMarkReferenceKey(t *testing.T) {
	cases := []struct {
		value  string
		want   string
		isMark bool
	}{
		{"<secret:router>", "router", true},
		{"<redacted:secret:router>", "router", true},
		{"<secret:hidden>", "", false},
		{"Bearer <secret:router>", "", false},
		{"<secret:router> and more", "", false},
		{"router", "", false},
	}
	for _, tc := range cases {
		got, ok := markReferenceKey(tc.value)
		if ok != tc.isMark || got != tc.want {
			t.Fatalf("markReferenceKey(%q) = %q, %v; want %q, %v", tc.value, got, ok, tc.want, tc.isMark)
		}
	}
}

func TestPlaceholderArgsSkipsExplicitPlaceholders(t *testing.T) {
	explicit := map[string]any{"$secret": "<secret:router>"}
	out, keys := placeholderArgs(map[string]any{"token": explicit, "auth": "Bearer <secret:other>"})
	if !reflect.DeepEqual(out.(map[string]any)["token"], explicit) {
		t.Fatalf("explicit placeholder was rewritten: %#v", out)
	}
	if !reflect.DeepEqual(keys, []string{"other"}) {
		t.Fatalf("host-check keys must come from rewritten marks only: %v", keys)
	}
}
