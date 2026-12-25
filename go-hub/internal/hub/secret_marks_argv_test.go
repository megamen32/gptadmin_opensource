package hub

import (
	"reflect"
	"testing"
)

// Pure table tests for the argv rewrite. Each row is an argv with marks and the
// argv that the rewrite must produce. Marks are numbered from GPTADMIN_MARK_1.

func TestArgvStrings(t *testing.T) {
	tests := []struct {
		name string
		raw  any
		want []string
		ok   bool
	}{
		{"any strings", []any{"a", "b"}, []string{"a", "b"}, true},
		{"string slice", []string{"a", ""}, []string{"a", ""}, true},
		{"non string element refused", []any{"a", 1}, nil, false},
		{"not a list", "echo", nil, false},
		{"nil", nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := argvStrings(tt.raw)
			if ok != tt.ok || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("argvStrings = %q, %v; want %q, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestShellScriptIndex(t *testing.T) {
	tests := []struct {
		name string
		argv []string
		want int
		ok   bool
	}{
		{"bash -c", []string{"bash", "-c", "x"}, 2, true},
		{"absolute sh -lc", []string{"/usr/bin/sh", "-lc", "x"}, 2, true},
		{"dash -euc", []string{"dash", "-euc", "x"}, 3, true},
		{"zsh with -o pipefail before", []string{"zsh", "-o", "pipefail", "-c", "x"}, 4, true},
		{"bash -e then -c", []string{"bash", "-e", "-c", "x"}, 3, true},
		{"no script word", []string{"bash", "-c"}, 0, false},
		{"file script is not a -c form", []string{"bash", "script.sh"}, 0, false},
		{"double dash stops option parsing", []string{"bash", "--", "-c"}, 0, false},
		{"not a shell", []string{"python3", "-c", "x"}, 0, false},
		{"no -c option", []string{"bash", "-s", "x"}, 0, false},
		{"empty", []string{}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := shellScriptIndex(tt.argv)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("shellScriptIndex = %d, %v; want %d, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestRewriteArgvMarksTable(t *testing.T) {
	const k = "router-admin"
	tests := []struct {
		name     string
		argv     []string
		reserved string
		first    int
		want     []string
		env      map[string]string
		left     []string
	}{
		{"no marks unchanged", []string{"echo", "hi"}, "", 1, []string{"echo", "hi"}, map[string]string{}, nil},
		{"mark inside a word", []string{"curl", "--data-urlencode", "password=<secret:" + k + ">", "http://router.lan/login"}, "", 1,
			[]string{"sh", "-c", `exec 'curl' '--data-urlencode' 'password='"${GPTADMIN_MARK_1}"'' 'http://router.lan/login'`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"word that is one mark", []string{"echo", "<secret:" + k + ">"}, "", 1,
			[]string{"sh", "-c", `exec 'echo' ''"${GPTADMIN_MARK_1}"''`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"empty argument kept", []string{"printf", "%s", "", "<secret:" + k + ">"}, "", 1,
			[]string{"sh", "-c", `exec 'printf' '%s' '' ''"${GPTADMIN_MARK_1}"''`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"argv0 starting with dash runs as a command", []string{"-x", "<secret:" + k + ">"}, "", 1,
			[]string{"sh", "-c", `command -- '-x' ''"${GPTADMIN_MARK_1}"''`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"argv0 with equals is quoted", []string{"a=b", "<secret:" + k + ">"}, "", 1,
			[]string{"sh", "-c", `exec 'a=b' ''"${GPTADMIN_MARK_1}"''`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"equals inside an argument", []string{"env", "A=<secret:" + k + ">"}, "", 1,
			[]string{"sh", "-c", `exec 'env' 'A='"${GPTADMIN_MARK_1}"''`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"single quote in an argument", []string{"echo", "it's <secret:" + k + ">"}, "", 1,
			[]string{"sh", "-c", `exec 'echo' 'it'\''s '"${GPTADMIN_MARK_1}"''`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"bash -c script is rewritten in place", []string{"bash", "-c", "printf '%s' <secret:" + k + ">"}, "", 1,
			[]string{"bash", "-c", `printf '%s' "${GPTADMIN_MARK_1}"`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"options before -c are kept", []string{"/bin/bash", "-e", "-o", "pipefail", "-c", "echo <secret:" + k + ">"}, "", 1,
			[]string{"/bin/bash", "-e", "-o", "pipefail", "-c", `echo "${GPTADMIN_MARK_1}"`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"combined -lc", []string{"sh", "-lc", "echo <secret:" + k + ">"}, "", 1,
			[]string{"sh", "-lc", `echo "${GPTADMIN_MARK_1}"`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"double dash is not a script", []string{"bash", "--", "<secret:" + k + ">"}, "", 1,
			[]string{"sh", "-c", `exec 'bash' '--' ''"${GPTADMIN_MARK_1}"''`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"script file is not rewritten as code", []string{"bash", "script.sh", "<secret:" + k + ">"}, "", 1,
			[]string{"sh", "-c", `exec 'bash' 'script.sh' ''"${GPTADMIN_MARK_1}"''`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"positional mark after script uses quoting", []string{"sh", "-c", `echo "$1"`, "x", "<secret:" + k + ">"}, "", 1,
			[]string{"sh", "-c", `exec 'sh' '-c' 'echo "$1"' 'x' ''"${GPTADMIN_MARK_1}"''`}, map[string]string{"GPTADMIN_MARK_1": k}, nil},
		{"script and positional marks share numbering", []string{"bash", "-c", `echo <secret:a> "$0"`, "<secret:b>"}, "", 1,
			[]string{"bash", "-c", `exec 'bash' '-c' 'echo "${GPTADMIN_MARK_1}" "$0"' ''"${GPTADMIN_MARK_2}"''`},
			map[string]string{"GPTADMIN_MARK_1": "a", "GPTADMIN_MARK_2": "b"}, nil},
		{"hidden placeholder stays text", []string{"echo", "<secret:hidden>"}, "", 1,
			[]string{"echo", "<secret:hidden>"}, map[string]string{}, []string{markNoteHidden()}},
		{"comment in script stays text", []string{"sh", "-c", "echo x # <secret:" + k + ">"}, "", 1,
			[]string{"sh", "-c", "echo x # <secret:" + k + ">"}, map[string]string{}, []string{markNoteComment(k)}},
		{"reserved name is skipped", []string{"echo", "<secret:" + k + ">"}, "GPTADMIN_MARK_1", 1,
			[]string{"sh", "-c", `exec 'echo' ''"${GPTADMIN_MARK_2}"''`}, map[string]string{"GPTADMIN_MARK_2": k}, nil},
		{"first index is honoured", []string{"echo", "<secret:" + k + ">"}, "", 3,
			[]string{"sh", "-c", `exec 'echo' ''"${GPTADMIN_MARK_3}"''`}, map[string]string{"GPTADMIN_MARK_3": k}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rewriteArgvMarks(tt.argv, tt.reserved, tt.first)
			if !reflect.DeepEqual(got.argv, tt.want) {
				t.Fatalf("argv\n got %q\nwant %q", got.argv, tt.want)
			}
			if !reflect.DeepEqual(got.env, tt.env) {
				t.Fatalf("env = %v, want %v", got.env, tt.env)
			}
			if !reflect.DeepEqual(got.left, tt.left) && !(len(got.left) == 0 && len(tt.left) == 0) {
				t.Fatalf("left = %q, want %q", got.left, tt.left)
			}
		})
	}
}
