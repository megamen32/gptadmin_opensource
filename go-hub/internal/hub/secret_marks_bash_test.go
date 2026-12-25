package hub

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// runMarkScriptThroughBash rewrites script, runs the result with real bash and
// returns its standard output. The mark's value reaches bash only through the
// environment variables that the rewrite names.
func runMarkScriptThroughBash(t *testing.T, script, key, value string) string {
	t.Helper()
	out, env, _ := rewriteShellMarks(script)
	if _, err := exec.LookPath("bash"); err != nil {
		t.Fatalf("bash is required for this test: %v", err)
	}
	cmd := exec.Command("bash", "-c", out)
	cmd.Env = os.Environ()
	for name, marked := range env {
		if marked != key {
			t.Fatalf("unexpected mark %q in rewrite of %q", marked, script)
		}
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("bash failed for rewritten %q: %v", out, err)
	}
	return string(stdout)
}

// A1 corruption: a byte at or above 0x80 written one at a time must stay the same byte.
func TestShellMarkRewritePreservesNonASCIIBytesThroughBash(t *testing.T) {
	const key = "router-admin"
	const value = "p w'\"$`;*\\ x"
	mark := "<secret:" + key + ">"
	cases := []struct {
		name   string
		script string
		// want is the expected stdout; {V} stands for the value when the mark was rewritten.
		want string
	}{
		{"code word", "printf '%s' Привет🔑" + mark, "Привет🔑{V}"},
		{"single quoted", "printf '%s' 'Привет 🔑 " + mark + "'", "Привет 🔑 {V}"},
		{"double quoted", `printf '%s' "Привет 🔑 ` + mark + `"`, "Привет 🔑 {V}"},
		{"ansi quoted", "printf '%s' $'Привет 🔑 " + mark + "'", "Привет 🔑 {V}"},
		{"command substitution", `printf '%s' "$(printf '%s' 'Привет 🔑 ` + mark + `')"`, "Привет 🔑 {V}"},
		{"comment left as text", "printf '%s' ok # Привет 🔑 " + mark, "ok"},
		{"heredoc left as text", "cat <<EOF\nПривет 🔑 " + mark + "\nEOF\n", "Привет 🔑 " + mark + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runMarkScriptThroughBash(t, tc.script, key, value)
			want := strings.ReplaceAll(tc.want, "{V}", value)
			if got != want {
				t.Fatalf("stdout bytes differ\n got % x\nwant % x", got, want)
			}
		})
	}
}
