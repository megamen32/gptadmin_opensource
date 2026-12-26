package hub

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests run a real Hub and real executors: a call goes in through /mcp,
// and the journal is read back through calls_recent and the admin API.

func opCalls(t *testing.T, h opHub, args string) map[string]any {
	t.Helper()
	out := opRPC(t, h, "tools/call", map[string]any{"name": "ro", "arguments": map[string]any{"code": `return await mcp.call("hub","calls_recent",` + args + `);`}})
	return mapValue(mapValue(out["structuredContent"])["result"])
}

func opAdmin(t *testing.T, h opHub, query string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest("GET", h.addr+"/admin/api/calls?"+query, nil)
	req.Header.Set("Authorization", "Bearer compact-admin")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	if res.StatusCode != 200 || json.Unmarshal(raw, &out) != nil {
		t.Fatalf("admin calls: %d %.300s", res.StatusCode, raw)
	}
	return out
}

func requestsOf(rows any) string {
	var out []string
	for _, row := range sliceValue(rows) {
		out = append(out, firstString(mapValue(row), "request"))
	}
	return strings.Join(out, "|")
}

func journalText(t *testing.T, dir string) string {
	t.Helper()
	var text strings.Builder
	files, _ := filepath.Glob(filepath.Join(dir, "identity", "calls", "*.gz"))
	for _, name := range files {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := gzip.NewReader(bytes.NewReader(data)); err == nil {
			_, _ = io.Copy(&text, r) // the last block may still be open
		}
	}
	return text.String()
}

func TestCallsRecentShowsWhatRan(t *testing.T) {
	h := startOpHub(t, t.TempDir())
	startOpExecutor(t, observeOpQueue(t, h), t.TempDir())
	opReceipt(t, h, opStart(t, h, "echo first; printf operation-done", ""))
	task := opStart(t, h, "echo 'второй' > /dev/null; printf operation-done", "")
	opReceipt(t, h, task)
	page := opCalls(t, h, `{}`)
	if got := requestsOf(page["calls"]); got != "echo 'второй' > /dev/null; printf operation-done|echo first; printf operation-done" {
		t.Fatalf("calls: %s\n%v", got, page)
	}
	row := mapValue(sliceValue(page["calls"])[0])
	if row["status"] != "completed" || fmt.Sprint(row["exit_code"]) != "0" || row["target"] != "shell:remote" || row["tool"] != "shell_exec" || firstString(row, "id") != firstString(task, "taskId") {
		t.Fatalf("row: %v", row)
	}
	if row["answer"] != "kept" || firstString(mapValue(row["read_answer"]), "name") != "job" {
		t.Fatalf("no way to the answer: %v", row)
	}
	one := opCalls(t, h, fmt.Sprintf(`{id:%q}`, firstString(task, "taskId")))
	if args := mapValue(mapValue(sliceValue(one["calls"])[0])["arguments"]); !strings.Contains(firstString(args, "cmd"), "второй") {
		t.Fatalf("one call: %v", one)
	}
	if got := requestsOf(opCalls(t, h, `{text:"FIRST"}`)["calls"]); got != "echo first; printf operation-done" {
		t.Fatalf("text filter: %s", got)
	}
	// A call that ended with an error is found by failed.
	opStart(t, h, "exit 7", "")
	opWait(t, "failed call is listed", func() bool { return requestsOf(opCalls(t, h, `{failed:true}`)["calls"]) == "exit 7" })
	if admin := opAdmin(t, h, "q=second&limit=5"); len(sliceValue(admin["calls"])) != 0 {
		t.Fatalf("admin filter: %v", admin)
	}
	admin := opAdmin(t, h, "limit=2")
	if got := requestsOf(admin["calls"]); got != "exit 7|echo 'второй' > /dev/null; printf operation-done" {
		t.Fatalf("admin: %s", got)
	}
	if next := opAdmin(t, h, "limit=2&cursor="+url.QueryEscape(firstString(admin, "next_cursor"))); requestsOf(next["calls"]) != "echo first; printf operation-done" || next["next_cursor"] != "" {
		t.Fatalf("admin next page: %v", next)
	}
}

func TestCallsRunningWithoutEnd(t *testing.T) {
	h, dir := startOpHub(t, t.TempDir()), t.TempDir()
	r := observeOpQueue(t, h)
	stop := startOpExecutor(t, r, dir)
	marker, gate := filepath.Join(dir, "effect"), filepath.Join(dir, "gate")
	opStart(t, h, "echo effect >> "+marker+"; while [ ! -f "+gate+" ]; do sleep 0.1; done", "")
	opWait(t, "started", func() bool { return opEffects(t, marker) == 1 })
	row := mapValue(sliceValue(opCalls(t, h, `{}`)["calls"])[0])
	if row["status"] != "running" || row["exit_code"] != nil {
		t.Fatalf("running call: %v", row)
	}
	// The record survives a killed executor: it was written before the end.
	stop()
	_ = os.WriteFile(gate, nil, 0600)
	startOpExecutor(t, r, dir)
	page := opCalls(t, h, `{}`)
	if got := requestsOf(page["calls"]); !strings.HasPrefix(got, "echo effect") {
		t.Fatalf("call lost with the process: %v", page)
	}
}

func TestCallsMergeMachinesAndNameSilentOnes(t *testing.T) {
	h := startOpHub(t, t.TempDir())
	stop := startOpExecutor(t, observeNamedQueue(t, h, "alpha"), t.TempDir())
	startOpExecutor(t, observeNamedQueue(t, h, "beta"), t.TempDir())
	var want []string
	for i := range 6 {
		cmd := fmt.Sprintf("printf operation-done; : %d", i)
		opReceipt(t, h, opStartOn(t, h, []string{"alpha", "beta"}[i%2], cmd, ""))
		want = append([]string{cmd}, want...)
	}
	var got []string
	cursor := ""
	for range 6 {
		page := opCalls(t, h, fmt.Sprintf(`{limit:2,cursor:%q}`, cursor))
		for _, row := range sliceValue(page["calls"]) {
			got = append(got, firstString(mapValue(row), "request"))
		}
		if cursor = firstString(page, "next_cursor"); cursor == "" {
			break
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("pages of two machines:\n got %q\nwant %q", got, want)
	}
	if got := requestsOf(opCalls(t, h, `{target:"shell:beta",limit:1}`)["calls"]); got != want[0] {
		t.Fatalf("one machine: %s", got)
	}
	stop()
	page := opCalls(t, h, `{}`)
	if page["complete"] != false || firstString(mapValue(page["unavailable_machines"]), "shell:alpha") == "" || len(sliceValue(page["calls"])) != 3 {
		t.Fatalf("silent machine is not named: %v", page)
	}
}

func TestCallsOwnOnly(t *testing.T) {
	h := startOpHub(t, t.TempDir())
	startOpExecutor(t, observeOpQueue(t, h), t.TempDir())
	const issuer = "https://operations.example"
	bearer, err := fixtureOAuthBearer(t, &Server{cfg: Config{PublicOrigin: issuer, MCPResource: issuer + "/mcp", OAuthClientSecret: strings.Repeat("q", 32)}})
	if err != nil {
		t.Fatal(err)
	}
	other := h
	other.token = bearer
	mine := opStart(t, h, "printf operation-done; : mine", "")
	opReceipt(t, h, mine)
	opReceipt(t, other, opStart(t, other, "printf operation-done; : theirs", ""))
	for _, c := range []struct {
		hub  opHub
		args string
		want string
	}{
		{h, `{}`, "printf operation-done; : mine"},
		{other, `{}`, "printf operation-done; : theirs"},
		{other, `{chat:"all",text:"mine"}`, ""},
		{other, fmt.Sprintf(`{id:%q}`, firstString(mine, "taskId")), ""},
	} {
		if got := requestsOf(opCalls(t, c.hub, c.args)["calls"]); got != c.want {
			t.Errorf("%s: got %q, want %q", c.args, got, c.want)
		}
	}
	if got := requestsOf(opAdmin(t, h, "")["calls"]); got != "printf operation-done; : theirs|printf operation-done; : mine" {
		t.Errorf("the owner sees every call: %q", got)
	}
}

func TestCallsPreviousExecutorNeedsUpdate(t *testing.T) {
	s := newSecretTestServer(t)
	s.cfg.ShellToken = "shell"
	poll := func() {
		r, _ := http.NewRequest("GET", "/queue/old?timeout=1&task_history=1", nil)
		r.Header.Set("Authorization", "Bearer shell")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
	}
	poll()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 4 {
			poll()
		}
	}()
	r, _ := http.NewRequest("GET", "/admin/api/calls", nil)
	r.Header.Set("Authorization", "Bearer "+s.cfg.CtlToken)
	w := httptest.NewRecorder()
	start := time.Now()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"problem":"needs_update"`) || time.Since(start) > 5*time.Second {
		t.Fatalf("previous executor: %d %s after %s", w.Code, w.Body, time.Since(start))
	}
	<-done
}

func TestCallsNeverHoldSecretValues(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	const value = "Violet-Tulip-9917"
	seed := New(Config{ConfigDir: root, CtlToken: "ctl", AdminPassword: "synthetic", PublicOrigin: "https://operations.example", MCPResource: "https://operations.example/mcp", OAuthClientSecret: strings.Repeat("q", 32)})
	added := vaultAdmin(t, seed, map[string]any{"action": "add", "visibility": "shared", "name": "deploy-key", "value": value, "confirm": true}, 200)
	ref := firstString(mapValue(sliceValue(added["items"])[0]), "secret_ref")
	if w := accessProfileTestRequest(t, seed, "PUT", "/admin/api/access-profiles/agents", map[string]any{"id": "agents", "name": "agents", "access_mode": "full", "approval_mode": approvalModeUnrestricted, "allowed_targets": []string{"*"}, "allowed_tools": []string{"ro", "exec", "shell_exec", "job", "secret_status"}}, map[string]string{"If-Match": "*"}); w.Code != 200 {
		t.Fatalf("profile: %d %s", w.Code, w.Body)
	}
	token, _, err := seed.issueManagedMCPTokenWithMode("agent", 7, seed.cfg.PublicOrigin, seed.cfg.MCPResource, "full", "agents")
	if err != nil {
		t.Fatal(err)
	}
	seed.Close()
	h := startOpHub(t, root)
	h.token = token
	startOpExecutor(t, observeOpQueue(t, h), dir)
	run := func(args string) {
		t.Helper()
		out := opRPC(t, h, "tools/call", map[string]any{"name": "exec", "arguments": map[string]any{"code": `return await mcp.call("shell:remote","shell_exec",` + args + `);`}})
		t.Logf("%.1800v", out)
		if text := fmt.Sprint(out); strings.Contains(text, value) || !strings.Contains(text, "completed") {
			t.Fatalf("call: %.1500s", text)
		}
	}
	run(fmt.Sprintf(`{cmd:"test -n \"$TOKEN\" && echo by-env",secret_env:{TOKEN:%q}}`, ref))
	run(fmt.Sprintf(`{cmd:"echo by-mark <secret:%s>"}`, ref))
	page := opCalls(t, h, `{}`)
	text, _ := json.Marshal(page)
	if len(sliceValue(page["calls"])) != 2 || strings.Contains(string(text), value) {
		t.Fatalf("calls: %s", text)
	}
	one := opCalls(t, h, fmt.Sprintf(`{id:%q}`, firstString(mapValue(sliceValue(page["calls"])[1]), "id")))
	if env := mapValue(mapValue(mapValue(sliceValue(one["calls"])[0])["arguments"])["env"]); env["TOKEN"] != "<secret:"+ref+">" {
		t.Fatalf("the reference is not shown: %v", one)
	}
	opWait(t, "journal on disk", func() bool { return strings.Contains(journalText(t, dir), "by-mark") })
	if disk := journalText(t, dir); strings.Contains(disk, value) || !strings.Contains(disk, "secret:"+ref) {
		t.Fatalf("journal file: %s", disk)
	}
}

// A large answer goes earlier than the record of its call. What is left says
// that the command finished, so nobody runs it again to find out.
func TestLargeAnswerGoesBeforeTheRecord(t *testing.T) {
	h, dir := startOpHub(t, t.TempDir()), t.TempDir()
	r := observeOpQueue(t, h)
	stop := startOpExecutor(t, r, dir)
	marker := filepath.Join(dir, "effect")
	small := opStart(t, h, "printf operation-done", "")
	large := opStart(t, h, "echo effect >> "+marker+"; head -c 300000 /dev/zero | tr '\\0' x; printf operation-done", "large-once")
	opReceipt(t, h, small)
	opWait(t, "large answer", func() bool {
		return opRPC(t, h, "tasks/get", map[string]any{"taskId": firstString(large, "taskId")})["status"] == "completed"
	})
	result := filepath.Join(dir, "outbox", "history", firstString(large, "taskId")+".result")
	size := func() int64 {
		info, err := os.Stat(result)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	if size() < 300000 {
		t.Fatalf("the answer is not stored: %d bytes", size())
	}
	opCalls(t, h, `{}`) // reading writes out the last second of records
	stop()
	// 60 of 72 hours: past the term of 300 KB, within the term of a small one.
	past := time.Now().Add(-60 * time.Hour)
	files, _ := filepath.Glob(filepath.Join(dir, "outbox", "history", "*"))
	for _, name := range files {
		_ = os.Chtimes(name, past, past)
	}
	startOpExecutor(t, r, dir)
	opWait(t, "large answer deleted", func() bool { return size() < 4096 })
	page := opCalls(t, h, `{}`)
	rows := sliceValue(page["calls"])
	if len(rows) != 2 || mapValue(rows[0])["answer"] != "deleted" || mapValue(rows[0])["status"] != "completed" || mapValue(rows[1])["answer"] != "kept" {
		t.Fatalf("calls: %v", page)
	}
	v := opRPC(t, h, "tasks/get", map[string]any{"taskId": firstString(large, "taskId")})
	raw, _ := json.Marshal(v)
	if v["status"] != "completed" || !strings.Contains(string(raw), "do not run it again") {
		t.Fatalf("receipt of the deleted answer: %.900s", raw)
	}
	opReceipt(t, h, small)
	// The same key still finds the finished call.
	again := opStart(t, h, "echo effect >> "+marker+"; head -c 300000 /dev/zero | tr '\\0' x; printf operation-done", "large-once")
	opWait(t, "answer to the repeated key", func() bool {
		return opRPC(t, h, "tasks/get", map[string]any{"taskId": firstString(again, "taskId")})["status"] != "working"
	})
	if opEffects(t, marker) != 1 {
		t.Fatal("the command ran again")
	}
}

func TestCallJournalBlockKeepsReferences(t *testing.T) {
	job := func(tool string, args, env map[string]any, request callRequest) *shellJob {
		return &shellJob{ToolName: tool, Arguments: args, Env: env, SecretValues: []string{"v4lue-one"}, callRequest: request}
	}
	long := strings.Repeat("a", 5000)
	for name, c := range map[string]struct {
		job  *shellJob
		want string
	}{
		"env":            {job("shell_exec", map[string]any{"cmd": "x"}, map[string]any{"T": "v4lue-one", "U": "plain"}, callRequest{Secrets: map[string]string{"T": "<secret:key>"}}), `{"scope":"operator","secrets":{"T":"<secret:key>"}}`},
		"env, restored":  {job("shell_exec", map[string]any{"cmd": "x"}, map[string]any{"T": "v4lue-one"}, callRequest{}), `{"scope":"operator","secrets":{"T":"<secret>"}}`},
		"child argument": {job("mcp_call", map[string]any{"password": "v4lue-one"}, nil, callRequest{Arguments: map[string]any{"password": "<secret:key>"}}), `{"arguments":{"password":"<secret:key>"},"scope":"operator"}`},
		"large":          {job("mcp_call", map[string]any{"b": "v4lue-one"}, nil, callRequest{Arguments: map[string]any{"b": "<secret:key>", "a": long}}), `{"arguments":{"argument_names":["a","b"],"note":"5037 bytes of arguments with secrets not kept"},"scope":"operator"}`},
	} {
		var got bytes.Buffer
		enc := json.NewEncoder(&got)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(callJournalBlock(c.job))
		if strings.TrimSpace(got.String()) != c.want {
			t.Errorf("%s:\n got %s want %s", name, got.String(), c.want)
		}
	}
	leaked := job("mcp_call", map[string]any{"text": "say v4lue-one"}, nil, callRequest{})
	if raw, _ := json.Marshal(callJournalBlock(leaked)); strings.Contains(string(raw), "v4lue-one") {
		t.Errorf("value without the caller's text: %s", raw)
	}
}
