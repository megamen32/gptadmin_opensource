package hub

import (
	"encoding/json"
	"strings"
	"testing"
)

// Build 1277 refuses a queued command whose sealed input has a field it does
// not know, and then no queued command of that server starts. A queue written
// by this build must stay readable after a return to 1277 or by a 1277 peer.
func TestQueuedMarkCommandStaysReadableByBuild1277(t *testing.T) {
	known := map[string]bool{"original_push": true, "original_command": true, "arguments": true, "cmd": true,
		"cwd": true, "env": true, "secret_values": true, "filesystem_acl": true}
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	createMarkSecretForTest(t, s, secretOwnerFingerprintValue("bearer:ctl"), "router-admin", nil, markTestValue)
	code, decoded, raw := postMarkRelay(t, s, "/mcp-relay/shell_exec", map[string]any{"target": "shell:test", "cmd": "echo <secret:router-admin>", "background": true})
	if code != 200 {
		t.Fatalf("queue failed: %d %s", code, raw)
	}
	job := queuedMarkJob(t, s, decoded)
	s.mu.Lock()
	job.ClientOperation = false // the relay route queues without a sealed input
	sealed, err := s.sealPendingShellInput(job)
	s.mu.Unlock()
	if err != nil || len(sealed) == 0 {
		t.Fatalf("seal: %d bytes, %v", len(sealed), err)
	}
	plain, err := s.openPendingValue(quorumPendingShellNamespace, job.ID, sealed)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(plain, &fields); err != nil {
		t.Fatal(err)
	}
	for name := range fields {
		if !known[name] {
			t.Errorf("build 1277 does not know the sealed field %q", name)
		}
	}
	// The command shown after a recovery then names the variable, never the value.
	if cmd := string(fields["cmd"]); !strings.Contains(cmd, "GPTADMIN_MARK_1") || strings.Contains(cmd, markTestValue) {
		t.Errorf("sealed cmd = %s", cmd)
	}
}
