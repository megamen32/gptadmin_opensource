package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// jobOutputCall is the client boundary: one MCP tools/call over HTTP. It
// returns the structured result and the size of the whole answer on the wire.
func jobOutputCall(t *testing.T, s *Server, method string, params map[string]any) (map[string]any, int) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer ctl")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	var decoded map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &decoded) != nil {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	result := mapValue(decoded["result"])
	if structured := mapValue(result["structuredContent"]); len(structured) > 0 {
		return structured, w.Body.Len()
	}
	return result, w.Body.Len()
}

func jobOutputTool(t *testing.T, s *Server, name string, args map[string]any) (map[string]any, int) {
	t.Helper()
	return jobOutputCall(t, s, "tools/call", map[string]any{"name": name, "arguments": args})
}

func longJobOutput(size int) string {
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, "строка %d: \"путь\" <a&b>\t/var/log/app-%d.log 🌍\n", i, i)
	}
	return b.String()
}

// followJobOutput does only what the answer says: it repeats next_call until
// there is none, and returns the encoded text the client collected.
func followJobOutput(t *testing.T, s *Server, out map[string]any) (string, int) {
	t.Helper()
	joined, calls := "", 0
	for next := mapValue(out["next_call"]); len(next) > 0; next = mapValue(out["next_call"]) {
		if calls++; calls > 200 {
			t.Fatal("next_call never ends")
		}
		out, _ = jobOutputTool(t, s, firstString(next, "name"), mapValue(next["arguments"]))
		part, ok := out["text"].(string)
		if !ok || part == "" || out["status"] == "failed" {
			t.Fatalf("next_call %v did not return the next part: %v", next, out)
		}
		joined += part
	}
	return joined, calls
}

func encodedJobText(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// A long result must arrive as one readable beginning, and the answer itself
// must hold the call that continues it.
func TestJobLongOutputContinuesByItsOwnNextCall(t *testing.T) {
	s, j := compactOutputFixture(t)
	defer s.Close()
	want := longJobOutput(30000)
	j.Result = map[string]any{"stdout": want, "stderr": "", "returncode": 0, "stdout_bytes": len(want)}
	out, wire := jobOutputTool(t, s, "job", map[string]any{"id": j.ID})
	head, _ := out["stdout"].(string)
	if len(head) < 4000 || !strings.HasPrefix(want, head) || !utf8.ValidString(head) {
		t.Fatalf("want a contiguous beginning of at least 4000 bytes, got %d bytes: %.300v", len(head), out)
	}
	if out["status"] != "completed" || out["job_id"] != j.ID || out["truncated"] != true {
		t.Fatalf("state, receipt or cut marker lost: %.300v", out)
	}
	if wire > 12000 {
		t.Fatalf("answer is not bounded: %d bytes", wire)
	}
	next := mapValue(out["next_call"])
	published, _ := jobOutputCall(t, s, "tools/list", map[string]any{})
	offered := false
	for _, tool := range outputRows(published["tools"]) {
		offered = offered || firstString(mapValue(tool), "name") == firstString(next, "name")
	}
	if !offered {
		t.Fatalf("next_call names a tool the client does not have: %v", next)
	}
	hint := firstString(out, "next_action")
	if !strings.Contains(hint, "do not run it again") {
		t.Fatalf("the answer does not say that the command finished: %q", hint)
	}

	// A client with a short tool list has no expand; the same page is one
	// ready exec program away.
	code := regexp.MustCompile(`return await mcp\.expand\([^)]*\)`).FindString(hint)
	viaExec, _ := jobOutputTool(t, s, "exec", map[string]any{"code": code})
	direct, _ := jobOutputTool(t, s, firstString(next, "name"), mapValue(next["arguments"]))
	viaText, directText := firstString(mapValue(viaExec["result"]), "text"), firstString(direct, "text")
	if viaText == "" || !strings.HasPrefix(directText, viaText) {
		t.Fatalf("the exec form %q does not return the same page: %.300v", code, viaExec)
	}

	rest, calls := followJobOutput(t, s, out)
	if got := strings.TrimSuffix(encodedJobText(head), `"`) + rest; got != encodedJobText(want) {
		t.Fatalf("parts do not rebuild the output: got %d bytes, want %d", len(got), len(encodedJobText(want)))
	}
	t.Logf("30 KB output: first answer %d bytes on the wire, %d characters of output, %d more calls", wire, utf8.RuneCountInString(head), calls)
}

func TestJobOrdinaryOutputIsNotCut(t *testing.T) {
	s, j := compactOutputFixture(t)
	defer s.Close()
	for _, size := range []int{900, 3000, 6000} {
		want := strings.Repeat("0123456789abcde\n", size/16)
		j.Result = map[string]any{"stdout": want, "stderr": "", "returncode": 0}
		out, wire := jobOutputTool(t, s, "job", map[string]any{"id": j.ID})
		if out["stdout"] != want || out["truncated"] != nil || out["next_call"] != nil {
			t.Fatalf("%d bytes were cut: %.300v", size, out)
		}
		t.Logf("%d bytes of output: %d bytes on the wire", size, wire)
	}
}

// Results without one dominant text are continued as the JSON they are.
func TestJobLongStructuredOutputContinues(t *testing.T) {
	s, j := compactOutputFixture(t)
	defer s.Close()
	rows := []any{}
	for i := range 900 {
		rows = append(rows, map[string]any{"id": i, "name": fmt.Sprintf("узел-%d", i)})
	}
	for name, tc := range map[string]struct {
		tool   string
		result map[string]any
	}{
		"rows":        {"mcp_call", map[string]any{"structuredContent": map[string]any{"rows": rows}}},
		"two streams": {"shell_exec", map[string]any{"stdout": longJobOutput(20000), "stderr": longJobOutput(20000), "returncode": 0}},
	} {
		t.Run(name, func(t *testing.T) {
			j.ToolName, j.Result = tc.tool, tc.result
			out, wire := jobOutputTool(t, s, "job", map[string]any{"id": j.ID})
			head, _ := out["text"].(string)
			if len(head) < 4000 || out["truncated"] != true || out["job_id"] != j.ID || wire > 20000 {
				t.Fatalf("wire=%d answer=%.300v", wire, out)
			}
			rest, _ := followJobOutput(t, s, out)
			var got map[string]any
			if json.Unmarshal([]byte(head+rest), &got) != nil {
				t.Fatal("parts do not rebuild the result")
			}
			for _, key := range []string{"stdout", "stderr"} {
				if tc.result[key] != nil && got[key] != tc.result[key] {
					t.Fatalf("%s lost", key)
				}
			}
			if name == "rows" && encodedJobText(got["result"]) != encodedJobText(jsonRoundTrip(tc.result)) {
				t.Fatal("rows lost")
			}
		})
	}
}

func TestJobLongGrepMeshTextContinues(t *testing.T) {
	s, j := compactOutputFixture(t)
	defer s.Close()
	lines := []any{}
	for i := range 700 {
		lines = append(lines, map[string]any{"line_number": i + 1, "text": fmt.Sprintf("содержание строки %d", i+1)})
	}
	data := map[string]any{"host_id": "test-host", "path": "/example", "partial": false, "chunks": []any{map[string]any{"start_line": 1, "end_line": 700, "lines": lines}}}
	j.ToolName, j.Arguments = "mcp_call", map[string]any{"ref": "GrepMesh", "name": "read_text"}
	j.Result = map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": "Child MCP tool completed"}}, "structuredContent": map[string]any{"ref": "GrepMesh", "name": "read_text", "result": grepTextResult(data)["result"]}}
	out, _ := jobOutputTool(t, s, "job", map[string]any{"id": j.ID})
	head, _ := mapValue(out["result"])["text"].(string)
	if len(head) < 4000 || !strings.HasPrefix(head, "1: содержание строки 1\n2: ") || out["truncated"] != true {
		t.Fatalf("readable text lost: %.300v", out)
	}
	rest, _ := followJobOutput(t, s, out)
	if !strings.HasSuffix(rest, `700: содержание строки 700"`) {
		t.Fatalf("the last line is unreachable: %.200q", rest)
	}
}

func TestJobOutputBudgetIsASetting(t *testing.T) {
	s, j := compactOutputFixture(t)
	defer s.Close()
	j.Result = map[string]any{"stdout": longJobOutput(12000), "stderr": "", "returncode": 0}
	sizes := []int{}
	for _, budget := range []int{2000, 30000} {
		if _, err := s.applyHubSettingsLocked(map[string]any{"job_output_default_bytes": budget}); err != nil {
			t.Fatal(err)
		}
		out, _ := jobOutputTool(t, s, "job", map[string]any{"id": j.ID})
		if size := len(encodedJobText(out)); size > budget {
			t.Fatalf("budget %d exceeded: %d", budget, size)
		} else if (out["truncated"] == true) != (budget == 2000) {
			t.Fatalf("budget %d: truncated=%v", budget, out["truncated"])
		} else {
			sizes = append(sizes, size)
		}
	}
	if sizes[0] >= sizes[1] {
		t.Fatalf("setting has no effect: %v", sizes)
	}
	for _, value := range []any{0, -1, 1 << 30, "8192", 8192.5} {
		if _, err := validateHubSettingValue("job_output_default_bytes", value); err == nil {
			t.Fatalf("invalid budget accepted: %v", value)
		}
	}
}

// A caller without expand must not be sent to a call it may not make. Profiles
// name each tool exactly, so an older name of job continues under that name.
func TestJobNextCallRespectsProfile(t *testing.T) {
	s, j := compactOutputFixture(t)
	defer s.Close()
	j.Result = map[string]any{"stdout": longJobOutput(30000), "stderr": "", "returncode": 0}
	for _, tool := range []string{"job", "get_mcp_job", "getMcpJob"} {
		r := requestWithAccessProfile(httptest.NewRequest(http.MethodPost, "/mcp", nil), AccessProfile{ID: "no-expand", AllowedTargets: []string{"*"}, AllowedTools: []string{tool}})
		out := mapValue(s.presentTokenOutput(r, tool, map[string]any{"id": j.ID}, shellJobResponse(j)))
		next := mapValue(out["next_call"])
		if out["truncated"] != true || firstString(next, "name") != tool || mapValue(next["arguments"])["detail"] != "full" || mapValue(next["arguments"])["id"] != j.ID {
			t.Fatalf("unusable continuation of %s: %v", tool, next)
		}
		if strings.Contains(firstString(out, "next_action"), "expand") {
			t.Fatalf("hint names a denied tool: %v", out["next_action"])
		}
	}
}

func TestExpandPageNamesTheNextCall(t *testing.T) {
	s := New(Config{})
	defer s.Close()
	id := s.rememberOperation(nil, "demo", "", map[string]any{"value": strings.Repeat("ж", 50)})
	page := s.expandOperation(nil, map[string]any{"id": id, "path": "/value", "limit": 40})
	next := mapValue(page["next_call"])
	args := mapValue(next["arguments"])
	if firstString(next, "name") != "expand" || args["id"] != id || args["path"] != "/value" || args["offset"] != page["next_offset"] || args["limit"] != 40 {
		t.Fatalf("page has no ready continuation: %v", page)
	}
	last := s.expandOperation(nil, map[string]any{"id": id, "path": "/value"})
	if last["next_call"] != nil {
		t.Fatalf("complete value offers a continuation: %v", last)
	}
}

// Other long answers keep their ranked preview, but the advice must work too.
func TestLongPreviewNamesACallThatWorks(t *testing.T) {
	s, _ := codeModeFixture(t)
	defer s.Close()
	value := map[string]any{"status": "completed", "note": strings.Repeat("данные ", 400)}
	out := mapValue(s.presentTokenOutput(nil, "demo", map[string]any{}, value))
	next := mapValue(out["next_call"])
	page := s.expandOperation(nil, mapValue(next["arguments"]))
	if out["truncated"] != true || firstString(next, "name") != "expand" || mapValue(page["data"])["note"] != value["note"] {
		t.Fatalf("advice leads nowhere: %.300v -> %.200v", out, page)
	}
	if strings.Contains(firstString(out, "next_action"), "content handle") {
		t.Fatalf("advice names a handle that expand refuses: %v", out["next_action"])
	}
}

// An acknowledged receipt is gone, so a cut answer must not point back to it.
func TestJobAcknowledgedOversizeStaysWhole(t *testing.T) {
	s, j := compactOutputFixture(t)
	defer s.Close()
	want := strings.Repeat("a", operationMaxItem+1000)
	j.Result = map[string]any{"stdout": want, "stderr": "", "returncode": 0}
	req := httptest.NewRequest(http.MethodGet, "/mcp-relay/job/"+j.ID+"?ack=true", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	var out map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("status=%d", w.Code)
	}
	if !strings.Contains(w.Body.String(), want) || out["next_call"] != nil {
		t.Fatalf("the only copy was cut: %d bytes answered, next_call=%v", w.Body.Len(), out["next_call"])
	}
}

// A page saved on the peer cannot be read on the node the client talks to.
func TestJobForwardedFromPeerContinuesByJob(t *testing.T) {
	s, j := compactOutputFixture(t)
	defer s.Close()
	j.Result = map[string]any{"stdout": longJobOutput(30000), "stderr": "", "returncode": 0}
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set(nodePeerHopHeader, "1")
	out := mapValue(s.presentTokenOutput(r, "job", map[string]any{"id": j.ID, "owner_target": "shell:test-host"}, shellJobResponse(j)))
	next := mapValue(out["next_call"])
	args := mapValue(next["arguments"])
	if firstString(next, "name") != "job" || args["owner_target"] != "shell:test-host" || args["detail"] != "full" {
		t.Fatalf("continuation is local to the peer: %v", next)
	}
}

func TestJobExecHintFitsExecAtAnyBudget(t *testing.T) {
	s, j := compactOutputFixture(t)
	defer s.Close()
	if _, err := s.applyHubSettingsLocked(map[string]any{"job_output_default_bytes": 40000}); err != nil {
		t.Fatal(err)
	}
	want := strings.Repeat("\"a\\\n\"", 30000)
	for name, result := range map[string]any{
		"escapes":  map[string]any{"stdout": want, "returncode": 0},
		"odd keys": map[string]any{"\a~/\U000f0000'\"": want},
	} {
		t.Run(name, func(t *testing.T) {
			j.Result = mapValue(result)
			if name == "odd keys" {
				j.ToolName = "mcp_call"
			}
			out, _ := jobOutputTool(t, s, "job", map[string]any{"id": j.ID})
			_, code, _ := strings.Cut(firstString(out, "next_action"), "code: ")
			page, _ := jobOutputTool(t, s, "exec", map[string]any{"code": code})
			next, _ := jobOutputTool(t, s, "expand", mapValue(mapValue(out["next_call"])["arguments"]))
			got, _ := mapValue(page["result"])["text"].(string)
			full, _ := next["text"].(string)
			if got == "" || !strings.HasPrefix(full, got) {
				t.Fatalf("exec form %.200q returned %.300v", code, page)
			}
		})
	}
}

// The exec form must fit whatever exec budget the owner set. Below a useful
// page it must not be offered at all.
func TestJobExecHintFollowsExecBudget(t *testing.T) {
	want := strings.Repeat("\"a\\\n\"", 30000)
	for _, budget := range []int{256, 1000, 4096, 16384} {
		t.Run(strconv.Itoa(budget), func(t *testing.T) {
			s, j := compactOutputFixture(t)
			defer s.Close()
			if _, err := s.applyHubSettingsLocked(map[string]any{"exec_output_default_bytes": budget}); err != nil {
				t.Fatal(err)
			}
			j.Result = map[string]any{"stdout": want, "returncode": 0}
			out, _ := jobOutputTool(t, s, "job", map[string]any{"id": j.ID})
			hint := firstString(out, "next_action")
			_, code, offered := strings.Cut(hint, "code: ")
			if !offered {
				if budget > 1000 || !strings.Contains(hint, `"detail":"full"`) {
					t.Fatalf("no way on without expand: %s", hint)
				}
				return
			}
			page, _ := jobOutputTool(t, s, "exec", map[string]any{"code": code})
			result := mapValue(page["result"])
			if text, _ := result["text"].(string); text == "" || mapValue(result["next_call"])["name"] != "expand" {
				t.Fatalf("exec form %.200q returned %.300v", code, page)
			}
		})
	}
}

func TestJobLegacyNameCanReadItsPages(t *testing.T) {
	s, j := compactOutputFixture(t)
	defer s.Close()
	j.Result = map[string]any{"stdout": longJobOutput(30000), "stderr": "", "returncode": 0}
	r := requestWithAccessProfile(httptest.NewRequest(http.MethodPost, "/mcp", nil), AccessProfile{ID: "legacy", AllowedTargets: []string{"*"}, AllowedTools: []string{"get_mcp_job", "expand"}})
	out := mapValue(s.presentTokenOutput(r, "get_mcp_job", map[string]any{"id": j.ID}, shellJobResponse(j)))
	page := s.expandOperation(r, mapValue(mapValue(out["next_call"])["arguments"]))
	if page["text"] == nil {
		t.Fatalf("page denied: %v", page)
	}
}

// A secret on the border of the cut must not show in two halves.
func TestJobCutNeverSplitsASecret(t *testing.T) {
	s := newSecretTestServer(t)
	secret := "Zq9-fixture-border-value"
	createReadySecretForTest(t, s, "BORDER", secret)
	raw := shellJobResponse(&shellJob{ID: "border", Server: "test-host", ToolName: "shell_exec", Status: "completed", Result: map[string]any{"stdout": strings.Repeat(secret, 2000), "returncode": 0}})
	out := mapValue(s.presentTokenOutput(nil, "job", map[string]any{"id": "border"}, raw))
	page := s.expandOperation(nil, mapValue(mapValue(out["next_call"])["arguments"]))
	answer := encodedJobText(out) + encodedJobText(page)
	if out["truncated"] != true || page["text"] == nil {
		t.Fatalf("not cut: %.300s", answer)
	}
	for _, half := range []string{"Zq9-", "fixture", "border-value"} {
		if strings.Contains(answer, half) {
			t.Fatalf("half of a secret is visible: %q", half)
		}
	}
}
