package hub

import (
	"net/http/httptest"
	"reflect"
	"testing"
)

// Finding 8: one function decides the marks of a shell_exec call. A target
// that is not a shell is never rewritten, so it has no display and no notes.
func TestMarkShellArgsAgreesWithDisplayAndNotes(t *testing.T) {
	s := newSecretTestServer(t)
	markShellAgentForTest(s, false)
	r := httptest.NewRequest("POST", "/mcp", nil)
	cases := []struct {
		name        string
		target      string
		args        map[string]any
		wantDisplay string
		wantNotes   bool
		wantChanged bool
	}{
		{"shell target rewrites and shows the caller's command", "shell:test", map[string]any{"cmd": "echo <secret:router>"}, "echo <secret:router>", false, true},
		{"shell target without marks has no display", "shell:test", map[string]any{"cmd": "echo plain"}, "", false, false},
		{"shell target heredoc has notes and no display", "shell:test", map[string]any{"cmd": "cat <<EOF\n<secret:router>\nEOF"}, "", true, false},
		{"non-shell target is never rewritten", "hub", map[string]any{"cmd": "echo <secret:router>"}, "", false, false},
		{"non-shell target heredoc has no notes", "hub", map[string]any{"cmd": "cat <<EOF\n<secret:router>\nEOF"}, "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			marked, err := s.markShellArgs(r, tc.target, tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if marked.display != tc.wantDisplay || (len(marked.notes) > 0) != tc.wantNotes || marked.changed != tc.wantChanged {
				t.Fatalf("display=%q notes=%v changed=%v; want display=%q notes=%v changed=%v",
					marked.display, marked.notes, marked.changed, tc.wantDisplay, tc.wantNotes, tc.wantChanged)
			}
			if !tc.wantChanged && !reflect.DeepEqual(marked.args, tc.args) {
				t.Fatalf("arguments changed without a rewrite: %v", marked.args)
			}
		})
	}
}
