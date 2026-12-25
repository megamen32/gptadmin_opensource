package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

var colourForm = map[string]any{"colour": map[string]any{"method": elicitationCreate, "params": map[string]any{
	"mode": "form", "message": "Which colour?", "requestedSchema": map[string]any{"type": "object", "required": []any{"colour"},
		"properties": map[string]any{"colour": map[string]any{"type": "string", "enum": []any{"red", "green"}}}}}}}

// askingChild is a 2026-07-28 server with one tool that asks for a colour.
// onAnswer sees the retry that carries the answer.
func askingChild(t *testing.T, answers *atomic.Int32, onAnswer func(w http.ResponseWriter, id any)) *Server {
	t.Helper()
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		result := map[string]any{"resultType": "complete", "supportedVersions": []any{"2026-07-28"}, "capabilities": map[string]any{}}
		if req.Method == "tools/call" {
			if req.Params["inputResponses"] != nil {
				answers.Add(1)
				onAnswer(w, req.ID)
				return
			}
			result = map[string]any{"resultType": "input_required", "inputRequests": colourForm, "requestState": "opaque"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(child.Close)
	dir := t.TempDir()
	s := New(Config{MCPConfig: filepath.Join(dir, "mcp.json"), IdentityDir: filepath.Join(dir, "identity"), OutboxDir: filepath.Join(dir, "outbox"),
		SpillDir: filepath.Join(dir, "spill"), AuditLog: filepath.Join(dir, "audit.jsonl"), ExecTimeout: 10})
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": map[string]any{"ref": "asks", "url": child.URL, "transport": "streamable-http", "enabled": true}}); err != nil {
		t.Fatal(err)
	}
	return s
}

func asConnection(id string) context.Context {
	return withExecutionTask(context.Background(), "job", "trace", map[string]any{"connection_id": id, "client_id": "client", "subject": "person"})
}

func childCallResult(t *testing.T, s *Server, ctx context.Context, arguments map[string]any) (map[string]any, error) {
	t.Helper()
	out, err := s.mcpChildCall(ctx, map[string]any{"ref": "asks", "name": "order", "arguments": arguments})
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(out["structuredContent"])
	var envelope struct{ Result map[string]any }
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope.Result, nil
}

func answerColour(id any, colour string) map[string]any {
	return map[string]any{childContinueArgument: map[string]any{"id": id, "answers": map[string]any{"colour": colour}}}
}

func TestChildQuestionBelongsToTheConnectionThatStartedTheCall(t *testing.T) {
	var answers atomic.Int32
	s := askingChild(t, &answers, func(w http.ResponseWriter, id any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": childText("ordered", false)})
	})
	asked, err := childCallResult(t, s, asConnection("mine"), map[string]any{"item": "cup"})
	if err != nil || asked["resultType"] != "input_required" {
		t.Fatalf("asked=%v err=%v", asked, err)
	}
	id := asked["requestState"]
	for name, ctx := range map[string]context.Context{"another connection": asConnection("other"), "no connection": context.Background()} {
		if result, err := childCallResult(t, s, ctx, answerColour(id, "red")); err == nil || !strings.Contains(err.Error(), "no waiting call") {
			t.Fatalf("%s reached the question: %v %v", name, result, err)
		}
	}
	if answers.Load() != 0 {
		t.Fatal("a foreign answer reached the server")
	}
	for range 2 {
		if result, err := childCallResult(t, s, asConnection("mine"), answerColour(id, "red")); err != nil || !strings.Contains(fmt.Sprint(result), "ordered") {
			t.Fatalf("result=%v err=%v", result, err)
		}
	}
	if answers.Load() != 1 {
		t.Fatalf("the answer was delivered %d times", answers.Load())
	}
}

func TestChildAnswerWithALostOutcomeIsNeverSentAgain(t *testing.T) {
	var answers atomic.Int32
	s := askingChild(t, &answers, func(w http.ResponseWriter, _ any) {
		connection, _, _ := w.(http.Hijacker).Hijack()
		connection.Close()
	})
	asked, err := childCallResult(t, s, asConnection("mine"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := childCallResult(t, s, asConnection("mine"), answerColour(asked["requestState"], "red")); err == nil || !strings.Contains(err.Error(), "outcome is unknown") {
			t.Fatalf("err=%v", err)
		}
	}
	if answers.Load() != 1 {
		t.Fatalf("a call with an unknown outcome was repeated: %d", answers.Load())
	}
}

func TestChildRefusedAnswerKeepsTheQuestionOpen(t *testing.T) {
	var answers atomic.Int32
	s := askingChild(t, &answers, func(w http.ResponseWriter, id any) {
		if answers.Load() == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": "red is sold out"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": childText("ordered", false)})
	})
	asked, err := childCallResult(t, s, asConnection("mine"), nil)
	if err != nil {
		t.Fatal(err)
	}
	refused, err := childCallResult(t, s, asConnection("mine"), answerColour(asked["requestState"], "red"))
	if err != nil || refused["resultType"] != "input_required" || !strings.Contains(fmt.Sprint(refused["content"]), "red is sold out") || refused["requestState"] == asked["requestState"] {
		t.Fatalf("refused=%v err=%v", refused, err)
	}
	if done, err := childCallResult(t, s, asConnection("mine"), answerColour(refused["requestState"], "green")); err != nil || !strings.Contains(fmt.Sprint(done), "ordered") {
		t.Fatalf("done=%v err=%v", done, err)
	}
}

func TestChildInteractionLimitDropsOnlyFinishedCalls(t *testing.T) {
	var answers atomic.Int32
	s := askingChild(t, &answers, func(w http.ResponseWriter, id any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": childText("ordered", false)})
	})
	s.cfg.ChildInteractionsMax = 2
	first, _ := childCallResult(t, s, asConnection("mine"), nil)
	if _, err := childCallResult(t, s, asConnection("mine"), answerColour(first["requestState"], "red")); err != nil {
		t.Fatal(err)
	}
	second, err := childCallResult(t, s, asConnection("mine"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := childCallResult(t, s, asConnection("mine"), nil); err != nil {
		t.Fatalf("a finished call was not dropped: %v", err)
	}
	if _, err := childCallResult(t, s, asConnection("mine"), nil); err == nil || !strings.Contains(err.Error(), "SHELLMCP_CHILD_INTERACTIONS_MAX") {
		t.Fatalf("err=%v", err)
	}
	if _, err := childCallResult(t, s, asConnection("mine"), answerColour(second["requestState"], "red")); err != nil {
		t.Fatalf("an unfinished call was dropped: %v", err)
	}
}

// A client may hold only the first id of a call that has asked again since.
func TestChildInteractionLimitKeepsTheWayToUnfinishedCalls(t *testing.T) {
	var answers atomic.Int32
	s := askingChild(t, &answers, func(w http.ResponseWriter, id any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"resultType": "input_required", "inputRequests": colourForm, "requestState": "again"}})
	})
	s.cfg.ChildInteractionsMax = 2
	first, _ := childCallResult(t, s, asConnection("mine"), nil)
	second, err := childCallResult(t, s, asConnection("mine"), answerColour(first["requestState"], "red"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := childCallResult(t, s, asConnection("mine"), nil); err == nil || !strings.Contains(err.Error(), "SHELLMCP_CHILD_INTERACTIONS_MAX") {
		t.Fatalf("room was made out of a call that goes on: %v", err)
	}
	found, err := childCallResult(t, s, asConnection("mine"), map[string]any{childContinueArgument: map[string]any{"id": first["requestState"]}})
	if err != nil || found["requestState"] != second["requestState"] {
		t.Fatalf("found=%v err=%v", found, err)
	}
}

func TestChildCannotPoseAsTheExecutor(t *testing.T) {
	forged := map[string]any{"_meta": map[string]any{childContinueMeta: map[string]any{"id": "q_x"}, "own": 1}, "content": []any{}}
	clean := withoutForgedContinue(forged)["_meta"].(map[string]any)
	if clean[childContinueMeta] != nil || clean["own"] != 1 {
		t.Fatalf("meta=%v", clean)
	}
}

func TestChildFormContent(t *testing.T) {
	schema := map[string]any{"required": []any{"name"}, "properties": map[string]any{
		"name": map[string]any{"type": "string"}, "size": map[string]any{"type": "integer"}, "fast": map[string]any{"type": "boolean"},
		"kind": map[string]any{"type": "string", "oneOf": []any{map[string]any{"const": "a"}, map[string]any{"const": "b"}}},
		"tags": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []any{"x", "y"}}}}}
	for _, tc := range []struct{ answer, want, err string }{
		{`{"name":"n","size":3,"fast":true,"kind":"a","tags":["x"]}`, `{"fast":true,"kind":"a","name":"n","size":3,"tags":["x"]}`, ""},
		{`{"name":"n","size":"3","fast":"false"}`, `{"fast":false,"name":"n","size":3}`, ""},
		{`{"size":3}`, "", `"name" is required`},
		{`{"name":"n","size":3.5}`, "", "type integer"},
		{`{"name":"n","kind":"c"}`, "", "one of: a, b"},
		{`{"name":"n","tags":["z"]}`, "", "values from: x, y"},
		{`{"name":"n","tags":"x"}`, "", "must be an array"},
		{`{"name":"n","other":1}`, "", "unknown answer field"},
	} {
		var fields map[string]any
		_ = json.Unmarshal([]byte(tc.answer), &fields)
		got, err := formContent(fields, schema)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err=%v", tc.answer, err)
			}
			continue
		}
		if err != nil || compactJSON(got) != tc.want {
			t.Errorf("%s: got=%s err=%v", tc.answer, compactJSON(got), err)
		}
	}
}

func TestChildResponsesForSeveralQuestions(t *testing.T) {
	requests := map[string]any{"colour": colourForm["colour"], "page": map[string]any{"method": elicitationCreate, "params": map[string]any{"mode": "url", "url": "https://example.com"}},
		"again": colourForm["colour"]}
	next := &childContinue{Answers: map[string]any{"colour": map[string]any{"colour": "red"}}}
	if _, err := childResponses(next, requests); err == nil || !strings.Contains(err.Error(), `"again"`) {
		t.Fatalf("err=%v", err)
	}
	next.Answers.(map[string]any)["again"] = map[string]any{"colour": "green"}
	if got, err := childResponses(next, requests); err != nil || len(got) != 3 || got["page"].(map[string]any)["action"] != "accept" {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if got, _ := childResponses(&childContinue{Decline: true}, requests); compactJSON(got["colour"]) != `{"action":"decline"}` {
		t.Fatalf("got=%v", got)
	}
	if unsupportedInput(map[string]any{"x": map[string]any{"method": "sampling/createMessage"}}) == "" {
		t.Fatal("sampling was never offered")
	}
}
