package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const remoteEchoValue = "synthetic-remote-echo-value"

// A node without the vault asks the writer for the value, then masks what the
// command prints. The agent must see the name it used, not <secret:hidden>:
// that is the text it can write back.
func TestRemoteSecretEchoKeepsTheNameTheCallerUsed(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	caller := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
	caller.Header.Set("Authorization", "Bearer "+token)
	if !member.mcpAuth(httptest.NewRecorder(), caller) {
		t.Fatal("member rejected caller")
	}
	ref := createMarkSecretForTest(t, writer, secretOwnerFingerprint(caller), "router-admin", nil, remoteEchoValue)
	// The first call only delivers the profile instructions; none of it runs.
	member.executeMCPTool(caller, "shell:member-a", "shell_exec", map[string]any{"cmd": "true"}, true, time.Second, "")

	for name, tc := range map[string]struct {
		args map[string]any
		want string
	}{
		"mark in the command": {map[string]any{"cmd": "echo <secret:router-admin>"}, "<secret:router-admin>"},
		"secret_env by name":  {map[string]any{"cmd": "echo $P", "secret_env": map[string]any{"P": "router-admin"}}, "<secret:router-admin>"},
		"secret_env by ref":   {map[string]any{"cmd": "echo $P", "secret_env": map[string]any{"P": ref.Ref}}, "<secret:" + ref.Ref + ">"},
	} {
		t.Run(name, func(t *testing.T) {
			result, status := member.executeMCPTool(caller, "shell:member-a", "shell_exec", tc.args, true, time.Second, "")
			id := firstString(result, "job_id")
			if id == "" {
				t.Fatalf("not queued: %d %v", status, result)
			}
			chunk, value, err := member.LocalOutputFilter(id)
			if err != nil || chunk == nil {
				t.Fatal("no output filter", err)
			}
			if got, _ := chunk("out "+remoteEchoValue+"\n", true); got != "out "+tc.want+"\n" {
				t.Errorf("stream = %q, want %q", got, tc.want)
			}
			filtered, err := value(map[string]any{"stdout": remoteEchoValue})
			if err != nil {
				t.Fatal(err)
			}
			shown := firstString(mapValue(member.maskOutput(caller, filtered, false)), "stdout")
			if shown != tc.want || strings.Contains(shown, remoteEchoValue) {
				t.Errorf("caller sees %q, want %q", shown, tc.want)
			}
		})
	}
}

func TestAttachedEchoMark(t *testing.T) {
	uses := &vaultUses{}
	uses.nameEcho("shared-value", "router-b")
	uses.nameEcho("shared-value", "router-a")
	uses.nameEcho("odd-value", "not a key")
	uses.nameEcho("", "empty")
	(*vaultUses)(nil).nameEcho("value", "key")
	for value, want := range map[string]string{
		"shared-value": "<secret:router-a>",
		"odd-value":    "<secret:hidden>",
		"unknown":      "<secret:hidden>",
		"":             "<secret:hidden>",
	} {
		if got := attachedEchoMark(uses.echoLabels, value); got != want {
			t.Errorf("%q shown as %q, want %q", value, got, want)
		}
	}
}

// A name that contains a protected value would be masked again by the next pass
// and come out broken, so such a value is shown as hidden.
func TestAttachedEchoMarkNeverContainsAValue(t *testing.T) {
	s := newSecretTestServer(t)
	createReadySecretForTest(t, s, "LOCAL", "database")
	labels := map[string]string{"admin": "router-admin", "first-value": "database-main", "second-value": "plain"}
	mask, err := s.buildOutputMask(false, true, false, []string{"admin", "first-value", "second-value"}, labels)
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		"admin":        "<secret:hidden>",
		"first-value":  "<secret:hidden>",
		"second-value": "<secret:plain>",
	} {
		once := mask.text(value)
		if once != want || mask.text(once) != want {
			t.Errorf("%q: first pass %q, second pass %q, want %q", value, once, mask.text(once), want)
		}
	}
}
