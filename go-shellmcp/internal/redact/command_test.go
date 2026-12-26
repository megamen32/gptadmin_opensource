package redact

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCommandHidesCredentialsAndKeepsTheRest(t *testing.T) {
	key := "gh" + "p_" + strings.Repeat("a1B2", 9)
	for in, want := range map[string]string{
		"git clone https://bob:example-pass@git.example/x.git":   "git clone https://bob:<redacted>@git.example/x.git",
		"curl -H 'Authorization: Bearer abcdef123456' https://x": "curl -H 'Authorization: Bearer <redacted>' https://x",
		"export GITHUB_TOKEN=" + key + " && make":                "export GITHUB_TOKEN=<redacted> && make",
		"echo " + key:                                                     "echo <redacted>",
		`DB_PASSWORD="two words" ./run --fast`:                            "DB_PASSWORD=<redacted> ./run --fast",
		"psql --password example-pass -h db":                              "psql --password <redacted> -h db",
		"sshpass -p example-pass ssh host":                                "sshpass -p <redacted> ssh host",
		`curl -d '{"password":"example-pass","user":"bob"}' x`:            `curl -d '{"password":<redacted>,"user":"bob"}' x`,
		"cat > k <<X\n-----" + "BEGIN OPENSSH PRIVATE KEY" + "-----\nabc": "cat > k <<X\n<redacted>",
		// References and ordinary commands stay as typed.
		`curl -H "Authorization: Bearer $TOKEN" x`:      `curl -H "Authorization: Bearer $TOKEN" x`,
		"TOKEN=$(cat /run/token) ./deploy":              "TOKEN=$(cat /run/token) ./deploy",
		"PASSWORD=${PASSWORD:-x} run":                   "PASSWORD=${PASSWORD:-x} run",
		"login --password <secret:site>":                "login --password <secret:site>",
		"tool --token-file /etc/token --password-stdin": "tool --token-file /etc/token --password-stdin",
		"grep -rn token src | head":                     "grep -rn token src | head",
		"systemctl status 'app' --no-pager":             "systemctl status 'app' --no-pager",
	} {
		if got := Command(in); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
		if again := Command(Command(in)); again != want {
			t.Errorf("not stable: %s", again)
		}
	}
}

func TestArgumentsHideNamedFields(t *testing.T) {
	var args any
	_ = json.Unmarshal([]byte(`{"path":"/x","password":"example-pass","headers":{"X-Api-Key":"abc","Accept":"json"},"token":"<secret:key>","max_tokens":5,"argv":["mysql","--password=example-pass"]}`), &args)
	raw, _ := json.Marshal(Arguments(args))
	var got, want any
	_ = json.Unmarshal(raw, &got)
	_ = json.Unmarshal([]byte(`{"path":"/x","password":"<redacted>","headers":{"X-Api-Key":"<redacted>","Accept":"json"},"token":"<secret:key>","max_tokens":5,"argv":["mysql","--password=<redacted>"]}`), &want)
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Errorf("got %s\nwant %s", a, b)
	}
}

func TestCommandStaysFastOnLongText(t *testing.T) {
	long := strings.Repeat("token secret password= a:b@c https://x:y ", 1600)
	began := time.Now()
	Command(long)
	if took := time.Since(began); took > time.Second {
		t.Fatalf("%d bytes took %s", len(long), took)
	}
}
