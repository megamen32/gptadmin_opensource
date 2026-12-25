package hub

import (
	"fmt"
	"strings"
	"testing"
)

// Finding 7: secret_notes from shell_exec reach a code_mode script that runs
// mcp.sh, so the script can return them to the caller.
func TestCodeModeShellKeepsSecretNotes(t *testing.T) {
	host := codeModeQuotedShellHost(t)
	r := codeModeHostRequest(t, host)
	code := "return await mcp.sh('fixture', \"cat <<EOF\\n<secret:router-admin>\\nEOF\\n\")"
	body, status := codeModeRun(t, host.server, r, map[string]any{"code": code, "timeout_ms": 10000})
	if status != 200 {
		t.Fatalf("exec %d %v", status, body)
	}
	got := mapValue(body["result"])
	notes, _ := got["secret_notes"].([]any)
	if len(notes) != 1 || !strings.Contains(fmt.Sprint(notes[0]), "inside a here-document was left as text") {
		t.Fatalf("secret_notes dropped on the way to the script: %#v", got)
	}
}
