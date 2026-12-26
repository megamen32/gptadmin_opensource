package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decodeObject(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestChildContinuationArguments(t *testing.T) {
	for _, tc := range []struct {
		args          string
		continues, at bool
	}{
		{`{"bezhands_continue":{"id":"q_1"}}`, true, true},
		{`{"bezhands_continue":{"id":"q_1","peek":true}}`, true, true},
		{`{"bezhands_continue":{"id":"q_1","answers":{}}}`, true, false},
		{`{"bezhands_continue":{"id":"q_1","decline":true}}`, true, false},
		{`{"bezhands_continue":{"id":"q_1","cancel":true}}`, true, false},
		{`{"bezhands_continue":{"id":"q_1","Answers":{"a":"red"}}}`, true, false},
		{`{"bezhands_continue":{"id":"q_1","CANCEL":true}}`, true, false},
		{`{"bezhands_continue":"{\"id\":\"q_1\",\"answers\":{}}"}`, true, false},
		{`{"bezhands_continue":{"id":"q_1"},"item":"cup"}`, false, false},
		{`{"item":"cup"}`, false, false},
	} {
		args := decodeObject(t, tc.args)
		if isChildContinuation(args) != tc.continues || childContinuationLooks(args) != tc.at {
			t.Errorf("%s: continues=%v looks=%v", tc.args, isChildContinuation(args), childContinuationLooks(args))
		}
	}
	args := map[string]any{"item": "cup"}
	if got := nativeChildContinuation(map[string]any{"requestState": "someone else's state"}, args); got["item"] != "cup" {
		t.Fatalf("foreign state changed the call: %v", got)
	}
	got, _ := json.Marshal(nativeChildContinuation(decodeObject(t, `{"requestState":"q_1","inputResponses":{"a":{"action":"accept"}}}`), args))
	if string(got) != `{"bezhands_continue":{"id":"q_1","responses":{"a":{"action":"accept"}}}}` {
		t.Fatalf("got %s", got)
	}
}

func TestClientShowsOnlyDeclaredQuestions(t *testing.T) {
	form := `{"a":{"method":"elicitation/create","params":{"mode":"form"}}}`
	url := `{"a":{"method":"elicitation/create","params":{"mode":"url"}}}`
	for _, tc := range []struct {
		elicitation, requests string
		want                  bool
	}{
		{`{"elicitation":{}}`, form, true}, {`{"elicitation":{"form":{}}}`, form, true}, {`{"elicitation":{"url":{}}}`, form, false},
		{`{"elicitation":{}}`, url, false}, {`{"elicitation":{"form":{},"url":{}}}`, url, true}, {`{}`, form, false}, {`{"elicitation":{}}`, `{}`, false},
	} {
		params := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/clientCapabilities": decodeObject(t, tc.elicitation)}}
		if got := clientShows(params, decodeObject(t, tc.requests)); got != tc.want {
			t.Errorf("%s with %s: %v", tc.elicitation, tc.requests, got)
		}
	}
}

func TestWaitingChildScriptView(t *testing.T) {
	result := decodeObject(t, `{"content":[],"_meta":{"io.gptadmin/continue":{"id":"q_1","status":"input_required","message":"Not sent.",
		"questions":[{"key":"a"}],"arguments":{"bezhands_continue":{"id":"q_1","answers":{"a":"<red|green>"}}}}}}`)
	waiting, ok := waitingChildCall(result)
	if !ok {
		t.Fatal("a waiting call was not recognised")
	}
	var view map[string]any
	// shell:<host> is how the job of a child call is recorded for mcp.tasks.
	for _, recorded := range []string{"control:lab", "shell:lab"} {
		target, tool := scriptChildTarget(recorded, "mcp_call", map[string]any{"ref": "shop", "name": "order"})
		view = waiting.scriptView(target, tool)
		code := firstString(mapValue(mapValue(view["next_call"])["arguments"]), "code")
		if want := `return await mcp.call("mcp:shell:lab:shop", "order", {"bezhands_continue":{"answers":{"a":"<red|green>"},"id":"q_1"}})`; code != want {
			t.Fatalf("%s: code %s", recorded, code)
		}
	}
	if target, tool := scriptChildTarget("shell:lab", "mcp_call", nil); target != "shell:lab" || tool != "mcp_call" {
		t.Fatalf("an address without a server was made up: %s %s", target, tool)
	}
	if view["message"] != "Not sent." || !strings.Contains(firstString(view, "next_action"), "Ask the person") {
		t.Fatalf("view %v", view)
	}
	if _, ok := waitingChildCall(map[string]any{"content": []any{}}); ok {
		t.Fatal("an ordinary result was taken for a waiting call")
	}
}

func TestChildErrorIsAToolResult(t *testing.T) {
	s := &Server{}
	got := s.presentChildResult(nil, Agent{}, "order", nil, false, map[string]any{"error": "sold out"})
	if text, _ := soleTextContent(got["content"]); text != "sold out" || got["isError"] != true {
		t.Fatalf("got %v", got)
	}
	own := map[string]any{"content": []any{}, "error": "a field of the tool itself"}
	if got := s.presentChildResult(nil, Agent{}, "order", nil, false, own); got["isError"] != nil {
		t.Fatalf("the child's own answer changed: %v", got)
	}
}

// Following one's own approved call needs no second approval and no write
// budget; starting a call, answering a question or an executor that would hand
// the continuation to the tool still does.
func TestFollowingAChildCallIsNotANewWrite(t *testing.T) {
	const child = "mcp:shell:lab:shop"
	for _, tc := range []struct {
		name, args string
		build      int
		free       bool
	}{
		{"look", `{"bezhands_continue":{"id":"q_1","peek":true}}`, 1278, true},
		{"cancel", `{"bezhands_continue":{"id":"q_1","cancel":true}}`, 1278, true},
		{"look at an older executor", `{"bezhands_continue":{"id":"q_1","peek":true}}`, 1277, false},
		{"answer", `{"bezhands_continue":{"id":"q_1","answers":{"a":"red"}}}`, 1278, false},
		{"decline", `{"bezhands_continue":{"id":"q_1","decline":true}}`, 1278, false},
		{"answer in capitals", `{"bezhands_continue":{"id":"q_1","Answers":{"a":"red"}}}`, 1278, false},
		{"decline in capitals", `{"bezhands_continue":{"id":"q_1","DECLINE":true}}`, 1278, false},
		{"answer in a string", `{"bezhands_continue":"{\"id\":\"q_1\",\"answers\":{\"a\":\"red\"}}"}`, 1278, false},
		{"no id", `{"bezhands_continue":{"peek":true}}`, 1278, false},
		{"own arguments beside it", `{"bezhands_continue":{"id":"q_1"},"item":"cup"}`, 1278, false},
		{"new call", `{"item":"cup"}`, 1278, false},
	} {
		s := New(Config{ConfigDir: t.TempDir()})
		s.agents["shell:lab"] = &Agent{AgentID: "shell:lab", Kind: "virtual_shell", Status: "online", Meta: map[string]any{
			"approved": true, "build_version": tc.build, "mcp_agents": []any{map[string]any{"ref": "shop", "name": "shop", "enabled": true}}}}
		profile := func(mode string) *http.Request {
			return requestWithAccessProfile(httptest.NewRequest("POST", "/mcp", nil), AccessProfile{ID: "p", ApprovalMode: mode})
		}
		args := decodeObject(t, tc.args)
		if _, asked := s.approvalGate(profile(approvalModeAskBeforeWrite), child, "order", args, ""); asked == tc.free {
			t.Errorf("%s: approval asked=%v", tc.name, asked)
		}
		s.boundedAutonomousGate(profile(approvalModeBoundedAutonomous), child, "order", args)
		if spent := len(s.autonomous) != 0; spent == tc.free {
			t.Errorf("%s: write budget spent=%v", tc.name, spent)
		}
		s.Close()
	}
}
