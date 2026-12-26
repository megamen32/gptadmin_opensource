package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// A child MCP server may answer a call with a question to the person or with
// work that goes on. Its executor keeps that call and gives out an id; this
// file only shows the waiting call to each client in the form it understands.
// See docs/MCP_SERVERS_FOR_OLD_CLIENTS.md.
const (
	childContinueArgument = "bezhands_continue"
	childContinueMeta     = "io.gptadmin/continue"
)

// isChildContinuation reports arguments that go on with a waiting call. They
// are not the tool's own arguments, so its input schema does not apply.
func isChildContinuation(args map[string]any) bool {
	return len(args) == 1 && args[childContinueArgument] != nil
}

// childContinuationOnly reports a continuation made of an id and nothing but
// the named fields. The node reads field names in any letter case, so a field
// that is not known here may be an answer.
func childContinuationOnly(args map[string]any, fields ...string) bool {
	next := mapValue(args[childContinueArgument])
	for key := range next {
		if key != "id" && !containsString(fields, key) {
			return false
		}
	}
	return isChildContinuation(args) && firstString(next, "id") != ""
}

// childContinuationLooks is true for a continuation that only asks how the
// call is going. Repeating it is a new question, not a repeated operation.
func childContinuationLooks(args map[string]any) bool {
	return childContinuationOnly(args, "peek")
}

// childContinuationBuild is the first executor that takes a continuation
// itself. An older one would hand it to the tool as ordinary arguments.
const childContinuationBuild = 1278

// followsOwnChildCall reports a look at a waiting child call, or its
// cancellation. The call was approved when it started and neither can start or
// answer anything, so an approval or the write budget is not due again.
func (s *Server) followsOwnChildCall(target string, args map[string]any) bool {
	if !childContinuationOnly(args, "peek", "cancel") {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	child, ok := s.exposedAgentByIDLocked(target)
	if !ok || !isChildMCPAgent(child) {
		return false
	}
	parent := s.agents[firstString(child.Meta, "parent_server_id")]
	return parent != nil && intFromAny(parent.Meta["build_version"]) >= childContinuationBuild
}

type waitingChild struct {
	ID, Status, Message string
	Arguments           map[string]any
	Questions           []any
	Requests            map[string]any
}

func waitingChildCall(result map[string]any) (waitingChild, bool) {
	state := mapValue(mapValue(result["_meta"])[childContinueMeta])
	id := firstString(state, "id")
	if id == "" {
		return waitingChild{}, false
	}
	questions, _ := state["questions"].([]any)
	return waitingChild{ID: id, Status: firstString(state, "status"), Message: firstString(state, "message"), Arguments: mapValue(state["arguments"]),
		Questions: questions, Requests: mapValue(result["inputRequests"])}, true
}

// scriptView is what mcp.call gives a script for a waiting call: what to ask
// and one complete next call for a model that repeats what it is told.
func (w waitingChild) scriptView(target, tool string) map[string]any {
	code := fmt.Sprintf("return await mcp.call(%s, %s, %s)", scriptLiteral(target), scriptLiteral(tool), scriptLiteral(w.Arguments))
	out := map[string]any{"status": w.Status, "next_call": map[string]any{"name": codeModeTool, "arguments": map[string]any{"code": code}}}
	if w.Message != "" {
		out["message"] = w.Message
	}
	if w.Status == "input_required" {
		out["questions"] = w.Questions
		out["next_action"] = "Ask the person these questions; do not answer for them. Then make next_call with their answers in place of the examples. If they refuse, send decline:true instead of answers."
		return out
	}
	out["next_action"] = "The tool is still working. Make next_call to get its result; it does not start the work again."
	return out
}

// scriptLiteral keeps < and > readable, unlike json.Marshal.
func scriptLiteral(value any) string {
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return strings.TrimSpace(out.String())
}

// scriptChildTarget names the child behind an mcp_call of control:<host>, or of
// shell:<host>, the form in which the job of any child call is recorded. A
// continuation has no ref or name of its own, so only the child's address takes it.
func scriptChildTarget(target, tool string, structured map[string]any) (string, string) {
	host, ok := strings.CutPrefix(target, "control:")
	if !ok {
		host, ok = strings.CutPrefix(target, "shell:")
	}
	if ref := firstString(structured, "ref"); ok && tool == "mcp_call" && ref != "" {
		return "mcp:shell:" + host + ":" + ref, firstString(structured, "name")
	}
	return target, tool
}

// nativeChildContinuation turns a client's own retry of an input_required
// result into the continuation argument that every route already carries.
func nativeChildContinuation(params, args map[string]any) map[string]any {
	id := firstString(params, "requestState")
	if !strings.HasPrefix(id, "q_") {
		return args
	}
	next := map[string]any{"id": id}
	if responses := mapValue(params["inputResponses"]); len(responses) > 0 {
		next["responses"] = responses
	}
	return map[string]any{childContinueArgument: next}
}

// clientShows reports whether the client declared, on this very request, that
// it can show each of these questions to the person itself.
func clientShows(params, requests map[string]any) bool {
	caps := mapValue(mapValue(params["_meta"])["io.modelcontextprotocol/clientCapabilities"])
	elicitation, declared := caps["elicitation"].(map[string]any)
	if !declared || len(requests) == 0 {
		return false
	}
	for _, item := range requests {
		_, form := elicitation["form"]
		_, url := elicitation["url"]
		if firstString(mapValue(mapValue(item)["params"]), "mode") == "url" {
			if !url {
				return false
			}
		} else if !form && url {
			return false
		}
	}
	return true
}

// presentChildResult is the last step of a direct child tools/call.
func (s *Server) presentChildResult(r *http.Request, agent Agent, tool string, params map[string]any, modern bool, result map[string]any) map[string]any {
	if waiting, ok := waitingChildCall(result); ok {
		if modern && waiting.Status == "input_required" && clientShows(params, waiting.Requests) {
			return map[string]any{"resultType": "input_required", "inputRequests": waiting.Requests, "requestState": waiting.ID}
		}
		out := map[string]any{"resultType": "complete", "content": result["content"], "_meta": result["_meta"]}
		if s.childToolPromisesStructure(r, agent, tool) {
			// Such a client refuses a plain text that is not marked as an error.
			out["isError"] = true
		}
		return out
	}
	if _, valid := result["content"]; valid {
		return result
	}
	if failure := childFailureText(result); failure != "" {
		return map[string]any{"resultType": "complete", "isError": true, "content": []any{map[string]any{"type": "text", "text": failure}}}
	}
	return result
}

// childFailureText is the executor's own error for a call that never became a
// tool result. Clients drop such an answer unread unless it is a tool result.
func childFailureText(result map[string]any) string {
	switch failure := result["error"].(type) {
	case string:
		return failure
	case map[string]any:
		return firstString(failure, "message", "code")
	}
	return ""
}

func (s *Server) childToolPromisesStructure(r *http.Request, agent Agent, tool string) bool {
	listed, rpcErr := s.agentToolsListForRequest(r, agent)
	if rpcErr != nil {
		return true
	}
	for _, definition := range mcpToolsFromResult(mapValue(listed)) {
		if firstString(mapValue(definition), "name") == tool {
			return mapValue(definition)["outputSchema"] != nil
		}
	}
	return true
}

// A Hub Task of a direct child endpoint ends when the child's own answer is
// final. Question keys carry the waiting call's id: one Task may ask several
// times, and a key must stay unique for as long as the Task lives.

func (s *Server) childTaskGet(r *http.Request, agent Agent, params map[string]any, task map[string]any) map[string]any {
	call := childMCPResponse(mapValue(mapValue(task["result"])["structuredContent"]))
	tool, result := firstString(call, "name"), mapValue(call["result"])
	if firstString(task, "status") != "completed" {
		return task
	}
	if tool == "" || len(result) == 0 {
		if failure := childFailureText(call); failure != "" {
			task["result"] = s.presentChildResult(r, agent, tool, params, true, call)
		}
		return task
	}
	if waiting, ok := waitingChildCall(result); ok {
		value, rpcErr := s.agentToolCall(r, agent, tool, map[string]any{childContinueArgument: map[string]any{"id": waiting.ID, "peek": true}})
		if rpcErr != nil {
			task["status"] = "working"
			task["statusMessage"] = firstString(mapValue(rpcErr), "message")
			delete(task, "result")
			return task
		}
		result = mapValue(value)
	}
	waiting, ok := waitingChildCall(result)
	if !ok || waiting.Status == "input_required" && !clientShows(params, waiting.Requests) {
		task["result"] = s.presentChildResult(r, agent, tool, params, true, result)
		return task
	}
	delete(task, "result")
	task["status"] = waiting.Status
	delete(task, "statusMessage")
	if waiting.Status == "input_required" {
		requests := map[string]any{}
		for key, request := range waiting.Requests {
			requests[waiting.ID+"."+key] = request
		}
		task["inputRequests"] = requests
	}
	return task
}

// childTaskContinue passes answers, or a cancellation, to the waiting call of
// a finished Hub job. ok is false when the job is not such a call.
func (s *Server) childTaskContinue(r *http.Request, agent Agent, task, responses map[string]any, cancel bool) (rpcErr any, ok bool) {
	call := childMCPResponse(mapValue(mapValue(task["result"])["structuredContent"]))
	waiting, waits := waitingChildCall(mapValue(call["result"]))
	if !waits {
		return nil, false
	}
	if cancel {
		_, rpcErr = s.agentToolCall(r, agent, firstString(call, "name"), map[string]any{childContinueArgument: map[string]any{"id": waiting.ID, "cancel": true}})
		return rpcErr, true
	}
	grouped := map[string]map[string]any{}
	for key, value := range responses {
		if id, own, found := strings.Cut(key, "."); found && strings.HasPrefix(id, "q_") {
			if grouped[id] == nil {
				grouped[id] = map[string]any{}
			}
			grouped[id][own] = value
		}
	}
	ids := make([]string, 0, len(grouped))
	for id := range grouped {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		// The rest of the tool may take long, so it runs as a job of its own;
		// the executor joins its outcome to the waiting call.
		answer := map[string]any{childContinueArgument: map[string]any{"id": id, "responses": grouped[id]}}
		response, status := s.executeMCPTool(r, agent.AgentID, firstString(call, "name"), answer, true, s.cfg.DefaultTimeout, "")
		if status >= 400 {
			return map[string]any{"code": -32000, "message": "the answer was not accepted", "data": response}, true
		}
	}
	return nil, true
}
