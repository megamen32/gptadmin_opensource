package hub

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// Test the exact native argv embedded in mcp.sh, with a real Bash process.
// The production failure was exit 0 with the later command silently skipped:
// a child process read the rest of the script as its stdin.
func TestShScriptSourceDoesNotBecomeStdin(t *testing.T) {
	var argv []string
	if err := json.Unmarshal([]byte(shellScriptArgsJS), &argv); err != nil {
		t.Fatal(err)
	}
	if len(argv) < 2 {
		t.Fatalf("invalid argv %#v", argv)
	}
	if _, err := exec.LookPath(argv[0]); err != nil {
		t.Skip("Bash unavailable")
	}
	cases := []struct {
		name, script, out string
		rc                int
	}{
		{"cat", "printf 'BEGIN\\n'\ncat >/dev/null\nprintf 'END\\n'\n", "BEGIN\nEND\n", 0},
		{"read", "if IFS= read -r s; then printf 'unexpected\\n'; else printf 'EOF\\n'; fi\nprintf 'DONE\\n'\n", "EOF\nDONE\n", 0},
		{"heredoc", "cat <<'EOF'\nliteral $HOME\nEOF\nprintf 'DONE\\n'\n", "literal $HOME\nDONE\n", 0},
		{"status", "printf 'EXECUTED\\n'\nexit 7\n", "EXECUTED\n", 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
			cmd.Stdin = strings.NewReader(tc.script)
			got, err := cmd.CombinedOutput()
			rc := 0
			if err != nil {
				if e, ok := err.(*exec.ExitError); ok {
					rc = e.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			if string(got) != tc.out || rc != tc.rc {
				t.Fatalf("script output mismatch: got %q rc %d; want %q rc %d", got, rc, tc.out, tc.rc)
			}
		})
	}
}
