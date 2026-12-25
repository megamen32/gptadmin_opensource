package hub

import (
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestSecretMarkLabel(t *testing.T) {
	tests := []struct {
		name    string
		secret  string
		visible []string
		want    string
	}{
		{"unique name", "router-admin", []string{"router-admin", "mail"}, "router-admin"},
		{"case-insensitive duplicate falls back to ref", "Router", []string{"router", "Router"}, "REF"},
		{"empty name is ref", "", []string{"mail"}, "REF"},
		{"hidden name is ref", "hidden", []string{"hidden"}, "REF"},
		{"name with space is ref", "my pass", []string{"my pass"}, "REF"},
		{"leading dot is ref", ".x", []string{".x"}, "REF"},
		{"65 chars is ref", strings.Repeat("a", 65), []string{strings.Repeat("a", 65)}, "REF"},
		{"64 chars is name", strings.Repeat("a", 64), []string{strings.Repeat("a", 64)}, strings.Repeat("a", 64)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := secretMarkLabel("REF", tt.secret, tt.visible); got != tt.want {
				t.Fatalf("label = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRewriteShellMarksText(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   string
		env    map[string]string
		left   []string
	}{
		{"outside quotes", `printf '%s' <secret:k>`, `printf '%s' "${GPTADMIN_MARK_1}"`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"double quotes", `printf '%s' "<secret:k>"`, `printf '%s' "${GPTADMIN_MARK_1}"`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"single quotes", `printf '%s' '<secret:k>'`, `printf '%s' ''"${GPTADMIN_MARK_1}"''`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"ansi quotes", `printf '%s' $'<secret:k>'`, `printf '%s' $''"${GPTADMIN_MARK_1}"$''`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"old redacted form", `printf '%s' "<redacted:secret:k>"`, `printf '%s' "${GPTADMIN_MARK_1}"`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"same key twice shares one name", `echo <secret:k> <secret:k>`, `echo "${GPTADMIN_MARK_1}" "${GPTADMIN_MARK_1}"`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"two keys number in order", `echo <secret:a> <secret:b>`, `echo "${GPTADMIN_MARK_1}" "${GPTADMIN_MARK_2}"`, map[string]string{"GPTADMIN_MARK_1": "a", "GPTADMIN_MARK_2": "b"}, nil},
		{"command substitution in code", `echo $(printf %s <secret:k>)`, `echo $(printf %s "${GPTADMIN_MARK_1}")`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"double quoted substitution with single inside", `echo "$(printf %s '<secret:k>')"`, `echo "$(printf %s ''"${GPTADMIN_MARK_1}"'')"`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"nested quotes in substitution", `echo "a $(echo "<secret:k>") b"`, `echo "a $(echo "${GPTADMIN_MARK_1}") b"`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"escaped quote in double stays in string", `echo "x\"<secret:k>"`, `echo "x\"${GPTADMIN_MARK_1}"`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"backslash in double before mark is not a mark", `echo "\<secret:k>"`, `echo "\<secret:k>"`, map[string]string{}, nil},
		{"escaped mark outside quotes is not a mark", `echo \<secret:k>`, `echo \<secret:k>`, map[string]string{}, nil},
		{"single quote escape then mark", `echo 'it'\''s <secret:k>'`, `echo 'it'\''s '"${GPTADMIN_MARK_1}"''`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"backquote substitution", "echo `printf %s <secret:k>`", "echo `printf %s \"${GPTADMIN_MARK_1}\"`", map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"comment is left", "echo x # <secret:k>", "echo x # <secret:k>", map[string]string{}, []string{markNoteComment("k")}},
		{"hash inside word is not a comment", "echo a#<secret:k>", "echo a#\"${GPTADMIN_MARK_1}\"", map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"heredoc body is left", "cat <<EOF\n<secret:k>\nEOF\necho <secret:j>", "cat <<EOF\n<secret:k>\nEOF\necho \"${GPTADMIN_MARK_1}\"", map[string]string{"GPTADMIN_MARK_1": "j"}, []string{markNoteHeredoc("k")}},
		{"quoted heredoc delimiter", "cat <<'END'\n<secret:k>\nEND\n", "cat <<'END'\n<secret:k>\nEND\n", map[string]string{}, []string{markNoteHeredoc("k")}},
		{"indented heredoc with dash", "cat <<-X\n\t<secret:k>\n\tX\n", "cat <<-X\n\t<secret:k>\n\tX\n", map[string]string{}, []string{markNoteHeredoc("k")}},
		{"hidden is left", `printf '%s' <secret:hidden>`, `printf '%s' <secret:hidden>`, map[string]string{}, []string{markNoteHidden()}},
		{"arithmetic shift is not a heredoc", `echo $((1<<2)) <secret:k>`, `echo $((1<<2)) "${GPTADMIN_MARK_1}"`, map[string]string{"GPTADMIN_MARK_1": "k"}, nil},
		{"name in script is skipped", `printf '%s %s' GPTADMIN_MARK_1 <secret:k>`, `printf '%s %s' GPTADMIN_MARK_1 "${GPTADMIN_MARK_2}"`, map[string]string{"GPTADMIN_MARK_2": "k"}, nil},
		{"no marks is unchanged", `echo "hello" 'world'`, `echo "hello" 'world'`, map[string]string{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, env, left := rewriteShellMarks(tt.script)
			if out != tt.want {
				t.Fatalf("out = %q, want %q", out, tt.want)
			}
			if len(env) != len(tt.env) || (len(env) > 0 && !reflect.DeepEqual(env, tt.env)) {
				t.Fatalf("env = %v, want %v", env, tt.env)
			}
			if !reflect.DeepEqual(left, tt.left) {
				t.Fatalf("left = %q, want %q", left, tt.left)
			}
		})
	}
}

// Real bash decides whether the value reaches the program byte for byte.
func TestRewriteShellMarksRoundTripWithBash(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	values := []string{
		"plain",
		"with space",
		`it's "quoted"`,
		"$HOME `id` $(id)",
		"a;b && c | d",
		"line one\nline two",
		"star * and ?",
		`back\slash \n \$ \"`,
		"tab\there",
		"  leading and trailing  ",
	}
	scripts := []struct {
		name   string
		script string
		want   func(string) string
	}{
		{"bare", `printf '%s' <secret:k>`, func(v string) string { return v }},
		{"double", `printf '%s' "<secret:k>"`, func(v string) string { return v }},
		{"single", `printf '%s' '<secret:k>'`, func(v string) string { return v }},
		{"ansi", `printf '%s' $'<secret:k>'`, func(v string) string { return v }},
		{"old form", `printf '%s' "<redacted:secret:k>"`, func(v string) string { return v }},
		{"mixed in one word", `printf '%s' pre'<secret:k>'"<secret:k>"post`, func(v string) string { return "pre" + v + v + "post" }},
		{"substitution", `printf '%s' "$(printf %s <secret:k>)"`, func(v string) string { return v }},
		{"inside dq substitution", `printf '%s' "$(printf %s '<secret:k>')"`, func(v string) string { return v }},
		{"backquote", "printf '%s' \"`printf %s <secret:k>`\"", func(v string) string { return v }},
		{"here-string", `cat <<< "<secret:k>"`, func(v string) string { return v + "\n" }},
		{"tight here-string", `cat <<<'<secret:k>'; printf '%s' <secret:k>`, func(v string) string { return v + "\n" + v }},
		{"two keys", `printf '%s|%s' <secret:k> <secret:j>`, func(v string) string { return v + "|" + v + "-two" }},
	}
	for _, sc := range scripts {
		for _, value := range values {
			t.Run(sc.name+"/"+strings.ReplaceAll(value, "\n", "\\n"), func(t *testing.T) {
				script := sc.script
				// The two-key case binds k to value and j to value plus a suffix.
				if sc.name == "two keys" {
					script = strings.ReplaceAll(script, "<secret:j>", "<secret:j>")
				}
				out, env, left := rewriteShellMarks(script)
				if len(left) != 0 {
					t.Fatalf("unexpected notes %q", left)
				}
				values := map[string]string{}
				for name, key := range env {
					switch key {
					case "k":
						values[name] = value
					case "j":
						values[name] = value + "-two"
					}
				}
				cmd := exec.Command("bash", "-c", out)
				cmd.Env = os.Environ()
				for name, v := range values {
					cmd.Env = append(cmd.Env, name+"="+v)
				}
				got, err := cmd.Output()
				if err != nil {
					t.Fatalf("bash failed: %v\nscript: %s", err, out)
				}
				want := sc.want(value)
				if sc.name == "two keys" {
					want = value + "|" + value + "-two"
				}
				if string(got) != want {
					t.Fatalf("stdout = %q, want %q\nscript: %s", got, want, out)
				}
			})
		}
	}
}

func TestMarkPlaceholder(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  map[string]any
		ok    bool
	}{
		{"whole mark", "<secret:router>", map[string]any{"$secret": "router"}, true},
		{"old form", "<redacted:secret:router>", map[string]any{"$secret": "router"}, true},
		{"bearer", "Bearer <secret:api>", map[string]any{"$secret": "api", "prefix": "Bearer "}, true},
		{"basic lowercase", "basic <secret:api>", map[string]any{"$secret": "api", "prefix": "basic "}, true},
		{"token", "token <secret:api>", map[string]any{"$secret": "api", "prefix": "token "}, true},
		{"longer text", "please use <secret:router> now", nil, false},
		{"prefix with trailing text", "Bearer <secret:api> x", nil, false},
		{"hidden never", "<secret:hidden>", nil, false},
		{"two marks", "<secret:a><secret:b>", nil, false},
		{"plain text", "router", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := markPlaceholder(tt.value)
			if ok != tt.ok || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v %v, want %v %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestPlaceholderArgsOnlyWholeStrings(t *testing.T) {
	in := map[string]any{"token": "<secret:api>", "url": "https://x.example/?q=<secret:api>", "list": []any{"Bearer <secret:api>"}}
	out, keys := placeholderArgs(in)
	if len(keys) == 0 {
		t.Fatal("whole-string marks were not replaced")
	}
	got := out.(map[string]any)
	if !reflect.DeepEqual(got["token"], map[string]any{"$secret": "api"}) {
		t.Fatalf("token = %v", got["token"])
	}
	if got["url"] != "https://x.example/?q=<secret:api>" {
		t.Fatalf("mark inside longer text changed: %v", got["url"])
	}
	if !reflect.DeepEqual(got["list"], []any{map[string]any{"$secret": "api", "prefix": "Bearer "}}) {
		t.Fatalf("list = %v", got["list"])
	}
	if _, keys := placeholderArgs(map[string]any{"url": "https://x.example/"}); len(keys) != 0 {
		t.Fatal("no mark must not change arguments")
	}
}

func TestMarkHostConflict(t *testing.T) {
	tests := []struct {
		name   string
		scopes []string
		text   string
		want   string
	}{
		{"same host", []string{"a.example"}, "curl https://a.example/x", ""},
		{"subdomain of scope", []string{"example.com"}, "curl https://api.example.com/x", ""},
		{"other host conflicts", []string{"a.example"}, "curl https://b.example/x", "b.example"},
		{"loopback allowed", []string{"a.example"}, "curl http://localhost:8080/", ""},
		{"ip loopback allowed", []string{"a.example"}, "curl http://127.0.0.1/", ""},
		{"any matching url allows", []string{"a.example"}, "curl https://b.example https://a.example", ""},
		{"no scopes allowed", nil, "curl https://b.example", ""},
		{"app scope is not a host", []string{"github"}, "curl https://b.example", ""},
		{"no urls allowed", []string{"a.example"}, "echo hello", ""},
		{"lookalike suffix conflicts", []string{"example.com"}, "curl https://evilexample.com", "evilexample.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := markHostConflict(tt.scopes, tt.text); got != tt.want {
				t.Fatalf("conflict = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRewriteShellArgMarks(t *testing.T) {
	helper := []any{}
	if err := json.Unmarshal([]byte(shellScriptArgsJS), &helper); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		args    map[string]any
		windows bool
		wantCmd string
		wantEnv map[string]any
		display string
		notes   int
		changed bool
		wantErr bool
	}{
		{"cmd rewritten into secret_env", map[string]any{"cmd": "echo <secret:k>"}, false, `echo "${GPTADMIN_MARK_1}"`, map[string]any{"GPTADMIN_MARK_1": "k"}, "echo <secret:k>", 0, true, false},
		{"existing secret_env kept", map[string]any{"cmd": "echo <secret:k>", "secret_env": map[string]any{"OTHER": "ref1"}}, false, `echo "${GPTADMIN_MARK_1}"`, map[string]any{"OTHER": "ref1", "GPTADMIN_MARK_1": "k"}, "echo <secret:k>", 0, true, false},
		{"invalid secret_env refused", map[string]any{"cmd": "echo <secret:k>", "secret_env": "x"}, false, "", nil, "", 0, false, true},
		{"no marks untouched", map[string]any{"cmd": "echo hi"}, false, "echo hi", nil, "", 0, false, false},
		{"windows leaves text and lists", map[string]any{"cmd": "echo <secret:k>"}, true, "echo <secret:k>", nil, "", 1, false, false},
		{"hidden listed not rewritten", map[string]any{"cmd": "echo <secret:hidden>"}, false, "echo <secret:hidden>", nil, "", 1, false, false},
		{"stdin outside helper stays text and is noted", map[string]any{"cmd": "echo hi", "argv": []any{"python3", "-"}, "stdin": "print(<secret:k>)"}, false, "echo hi", nil, "", 1, false, false},
		{"command alias", map[string]any{"command": "echo <secret:k>"}, false, `echo "${GPTADMIN_MARK_1}"`, map[string]any{"GPTADMIN_MARK_1": "k"}, "echo <secret:k>", 0, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := rewriteShellArgMarks(tt.args, tt.windows)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			key := "cmd"
			if _, ok := tt.args["command"]; ok {
				key = "command"
			}
			if got.args[key] != tt.wantCmd && tt.wantCmd != "" {
				t.Fatalf("cmd = %q, want %q", got.args[key], tt.wantCmd)
			}
			if tt.wantEnv != nil && !reflect.DeepEqual(got.args["secret_env"], tt.wantEnv) {
				t.Fatalf("secret_env = %v, want %v", got.args["secret_env"], tt.wantEnv)
			}
			if got.display != tt.display || len(got.notes) != tt.notes || got.changed != tt.changed {
				t.Fatalf("display=%q notes=%d changed=%v", got.display, len(got.notes), got.changed)
			}
		})
	}
}

func TestRewriteShellArgMarksMCPHelperStdin(t *testing.T) {
	helper := []any{}
	if err := json.Unmarshal([]byte(shellScriptArgsJS), &helper); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"argv": helper, "stdin": "echo <secret:k>\necho <secret:j>"}
	if !isMCPShHelperArgv(helper) || isMCPShHelperArgv([]any{"bash", "-c", "true"}) {
		t.Fatal("helper argv detection is wrong")
	}
	got, err := rewriteShellArgMarks(args, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.args["stdin"] != "echo \"${GPTADMIN_MARK_1}\"\necho \"${GPTADMIN_MARK_2}\"" {
		t.Fatalf("stdin = %q", got.args["stdin"])
	}
	if !reflect.DeepEqual(got.args["secret_env"], map[string]any{"GPTADMIN_MARK_1": "k", "GPTADMIN_MARK_2": "j"}) {
		t.Fatalf("secret_env = %v", got.args["secret_env"])
	}
}

func TestMarkUnknownErrorIsGeneric(t *testing.T) {
	err := markUnknownError("foo")
	want := "<secret:foo> is not a saved secret you can use. Find yours with secret_status or secret_request with scope."
	if err.Error() != want {
		t.Fatalf("error = %q", err.Error())
	}
}

func TestHasVisibleMark(t *testing.T) {
	tests := map[string]bool{
		"<secret:router-admin> here": true,
		"<secret:hidden>":            false,
		"no mark":                    false,
		"<redacted:secret:x>":        false,
	}
	for text, want := range tests {
		if got := hasVisibleMark(text); got != want {
			t.Fatalf("hasVisibleMark(%q) = %v, want %v", text, got, want)
		}
	}
}

// Refs are base64url, so they may begin with "-" or "_".
func TestMarksAcceptEveryRefStart(t *testing.T) {
	for _, ref := range []string{"_AAAAAAAAAAAAAAAAAAAAAAA", "-AAAAAAAAAAAAAAAAAAAAAAA", "AAAAAAAAAAAAAAAAAAAAAAAA"} {
		mark := secretMarkText(ref)
		if _, env, _ := rewriteShellMarks("echo " + mark); env["GPTADMIN_MARK_1"] != ref {
			t.Errorf("shell mark %s not recognised: %v", mark, env)
		}
		if !markFindPattern.MatchString(mark) || !visibleMarkPattern.MatchString(mark) {
			t.Errorf("mark %s not found in text", mark)
		}
	}
}
