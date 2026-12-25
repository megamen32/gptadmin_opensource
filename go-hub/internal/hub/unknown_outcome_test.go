package hub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// callNext makes the ready call of an answer the way a client would.
func callNext(t *testing.T, s *Server, r *http.Request, answer map[string]any) map[string]any {
	t.Helper()
	next := mapValue(answer["next_call"])
	if next["name"] != "ro" {
		t.Fatalf("no ready read-only call: %s", mustJSON(t, answer))
	}
	out, status := s.callCodeModeToolMode(r, mapValue(next["arguments"]), true)
	if status != http.StatusOK {
		t.Fatalf("the ready call failed: %d %s", status, mustJSON(t, out))
	}
	return mapValue(out["result"])
}

func TestUnknownOutcomeNamesOneCallThatRunsNothing(t *testing.T) {
	for _, code := range []string{
		"return await mcp.sh('fixture','change password')",
		"return await mcp.call('shell:fixture','shell_exec',{cmd:'change password'})",
	} {
		host := startCodeModeShellHost(t, func(string, map[string]any) (any, error) { return nil, errors.New("task_outcome_unknown") })
		r := codeModeHostRequest(t, host)
		out, status := codeModeRun(t, host.server, r, map[string]any{"code": code})
		answer := mapValue(mcpToolResult(out)["structuredContent"])
		if status != http.StatusConflict || firstString(mapValue(out["error"]), "code") != "task_outcome_unknown" || !strings.Contains(firstString(answer, "next_action"), "Do not send it again") {
			t.Fatalf("%s: %d %s", code, status, mustJSON(t, answer))
		}
		record := callNext(t, host.server, r, answer)
		if id := firstString(mapValue(mapValue(out["error"])["receipt"]), "job_id"); id == "" || record["taskId"] != id || record["status"] != "failed" {
			t.Fatalf("the ready call found another command: %s", mustJSON(t, record))
		}
		if n := host.agent.callCount(); n != 1 {
			t.Fatalf("the lookup ran the command: %d", n)
		}
	}
}

func TestWaitedUnknownOutcomeWarnsAgainstRepeat(t *testing.T) {
	host := startCodeModeShellHost(t, func(string, map[string]any) (any, error) { return nil, errors.New("task_outcome_unknown") })
	out, _ := codeModeRun(t, host.server, codeModeHostRequest(t, host), map[string]any{"code": "const x=await mcp.tasks.start('shell:fixture','shell_exec',{cmd:'x'}); return await mcp.tasks.wait(x.taskId,{timeout_ms:5000})"})
	if task := mapValue(out["result"]); task["status"] != "failed" || task["next_action"] != outcomeUnknownAction {
		t.Fatalf("%s", mustJSON(t, out))
	}
}

func TestOrdinaryFailureKeepsItsAdvice(t *testing.T) {
	for _, failed := range []map[string]any{
		{"status": "failed", "error": "no such host"},
		{"status": "failed", "executed": false, "error": map[string]any{"code": "task_outcome_unknown"}},
	} {
		if out := failedNextStep(failed); out["next_call"] != nil || strings.Contains(firstString(out, "next_action"), "unknown whether") || failed["next_action"] != nil {
			t.Fatalf("%v", out)
		}
	}
}

func TestUnfinishedWaitNamesTheNextWait(t *testing.T) {
	release := make(chan struct{})
	host := startCodeModeShellHost(t, func(string, map[string]any) (any, error) {
		<-release
		return codeModeShellResult(map[string]any{"returncode": 0, "stdout": "long-done", "stderr": ""}), nil
	})
	r := codeModeHostRequest(t, host)
	out, status := codeModeRun(t, host.server, r, map[string]any{"code": "const x=await mcp.tasks.start('shell:fixture','shell_exec',{cmd:'sleep'}); return await mcp.tasks.wait(x.taskId,{timeout_ms:50})"})
	task := mapValue(out["result"])
	if status != http.StatusOK || task["status"] != "working" || task["next_action"] != taskStillRunning {
		close(release)
		t.Fatalf("%d %s", status, mustJSON(t, out))
	}
	close(release)
	done := callNext(t, host.server, r, task)
	if done["status"] != "completed" || done["next_call"] != nil || !strings.Contains(string(mustJSON(t, done)), "long-done") || host.agent.callCount() != 1 {
		t.Fatalf("%s", mustJSON(t, done))
	}
}

// MCP clients show an HTTP error without its body. A tools/call whose delivery is
// uncertain must therefore come back as a tool result under the caller's own id.
func TestUnconfirmedDeliveryReachesTheModel(t *testing.T) {
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
	}))
	defer remote.Close()
	s := New(Config{AuthMode: "reader", ConfigDir: t.TempDir(), DefaultTimeout: 5 * time.Second})
	defer s.Close()
	s.nodePeerClient = remote.Client()
	send := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.proxyMemberRequest(w, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)), remote.URL, false)
		return w
	}
	w := send(`{"jsonrpc":"2.0","id":"call-7","method":"tools/call","params":{"name":"exec","arguments":{"code":"return 1"}}}`)
	var reply map[string]any
	mustUnmarshalBody(t, w, &reply)
	result := mapValue(reply["result"])
	answer := mapValue(result["structuredContent"])
	if w.Code != http.StatusOK || reply["id"] != "call-7" || result["isError"] != true || answer["outcome"] != "unknown" ||
		firstString(mapValue(answer["error"]), "code") != "task_outcome_unknown" || answer["next_action"] != deliveryUnknownMessage ||
		!strings.Contains(string(mustJSON(t, answer["next_call"])), "mcp.tasks.list") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	huge := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"x":"` + strings.Repeat("a", maxTrackedMCPBody) + `"}}`
	for _, body := range []string{`{"jsonrpc":"2.0","id":1,"method":"initialize"}`, `{"jsonrpc":"2.0","method":"tools/call"}`, huge} {
		if w := send(body); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"outcome":"unknown"`) || strings.Contains(w.Body.String(), `"executed"`) {
			t.Fatalf("%.60s: %d %s", body, w.Code, w.Body)
		}
	}
}

func TestLostPeerReceiptReachesTheModel(t *testing.T) {
	s := &Server{}
	send := func(body string, unknown bool) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.writeNodePeerFailure(w, "shell:peer", "https://peer", "/mcp", []byte(body), http.StatusGatewayTimeout, "no receipt", unknown)
		return w
	}
	const call = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"shell_exec"}}`
	if w := send(call, true); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"owner_target":"shell:peer"`) || !strings.Contains(w.Body.String(), "mcp.tasks.list") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := send(call, false); w.Code != http.StatusGatewayTimeout || strings.Contains(w.Body.String(), "mcp.tasks.list") {
		t.Fatalf("a read was called an unknown command: %d %s", w.Code, w.Body)
	}
}

func mustUnmarshalBody(t *testing.T, w *httptest.ResponseRecorder, into any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
}
