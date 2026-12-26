package hub

// Code Mode Tasks is a bridge to the existing durable MCP task ledger, not a
// second job queue. A start still traverses ordinary dispatch authorization,
// approval, schema validation, audit, idempotency and drain controls.
import (
	"context"
	"encoding/json"
	"github.com/fastschema/qjs"
	"net/http"
	"strings"
	"time"
)

func (b *codeModeBridge) createdTask(r *http.Request, response map[string]any, target, tool string) (any, bool, error) {
	id := firstString(response, "taskId", "task_id", "job_id")
	if id == "" {
		return nil, false, nil
	}
	// A durable handle must resolve under this caller before it is returned.
	hint := lookupHint(response)
	reply := b.server.lookupOwner(r, ownerRead{Action: "task", ID: id, Hint: hint})
	if reply.Failure != nil {
		return nil, true, b.fail(reply.Failure.Code, reply.Failure.Message, map[string]any{
			"taskId": id, "owner_id": hint.OwnerID, "owner_target": hint.OwnerTarget, "owner_endpoint": hint.OwnerEndpoint,
			"retryable": reply.Failure.Retryable, "target": target, "tool": tool,
		})
	}
	task := cloneMap(mapValue(reply.Value))
	if key, ok := response["idempotency_key"].(string); ok && key != "" {
		task["idempotency_key"] = key
	}
	if reply.OwnerID != "" {
		task["owner_id"] = reply.OwnerID
	}
	if hint.OwnerTarget != "" {
		task["owner_target"] = hint.OwnerTarget
		task["owner_endpoint"] = hint.OwnerEndpoint
	}
	task["resultType"] = "task"
	b.recordOrigin(target, tool)
	b.recordToolCall(target, tool, firstString(task, "status"))
	b.mu.Lock()
	b.lastReceipt = map[string]any{"taskId": id, "target": target, "tool": tool, "status": task["status"]}
	b.mu.Unlock()
	return task, true, nil
}

func (b *codeModeBridge) task(this *qjs.This) (*qjs.Value, error) {
	if err := b.entry(); err != nil {
		return nil, err
	}
	// Waiting observes already accepted work; it is bounded by the whole
	// Code Mode request, not the shorter single-dispatch relay timeout.
	_, err := b.remaining()
	remaining := time.Until(b.deadline)
	if err != nil {
		return nil, err
	}
	action := codeModeStringArg(this, 0)
	if offlineShellMCP(b.request) && action != "get" && action != "result" && action != "wait" {
		return nil, b.fail("forbidden", "offline task access is read-only", nil)
	}
	args := codeModeObjectArg(this, 1)
	request, requestErr := b.currentRequest()
	if requestErr != nil {
		return nil, requestErr
	}
	if action == "list" {
		limit := intFromAny(args["limit"])
		if limit == 0 {
			limit = 10
		}
		rows, listErr := b.server.listOwnedTasksForRequest(request, limit, firstString(args, "cursor"))
		if listErr != nil {
			return nil, b.fail("task_list_unavailable", listErr.Error(), nil)
		}
		b.recordToolCall("hub", "tasks/list", "completed")
		return b.jsonValue(this, rows), nil
	}
	id := firstString(args, "taskId")
	if id == "" || len(id) > 256 {
		return nil, b.fail("invalid_arguments", "taskId is required", nil)
	}
	switch action {
	case "get", "result", "wait", "cancel", "update":
	default:
		return nil, b.fail("invalid_arguments", "unknown Tasks action", nil)
	}
	if b.readOnly && (action == "cancel" || action == "update") {
		return nil, b.fail("forbidden", "read-only execution cannot modify tasks", nil)
	}
	// A child that still works is continued by its own address, so the control
	// needs no record here: another Hub may hold it, and authorizes the read.
	waitsElsewhere := func() map[string]any {
		reply := b.server.lookupOwner(request, ownerRead{Action: "task", ID: id, Hint: lookupHint(args)})
		task := mapValue(reply.Value)
		if _, _, _, ok := waitingChildTask(task); reply.Failure != nil || !ok {
			return nil
		}
		return task
	}
	reachable := true
	read := func(left time.Duration) (map[string]any, error) {
		// Controls keep their original local authorization and mutation path.
		var task map[string]any
		if action == "cancel" || action == "update" {
			value, rpcErr := b.server.mcpTaskGetForRequest(request, id, "")
			if rpcErr != nil {
				if task = waitsElsewhere(); task != nil {
					return task, nil
				}
				return nil, b.fail("task_unavailable", "task is absent or inaccessible to this caller", map[string]any{"taskId": id})
			}
			task = mapValue(value)
		} else {
			reply := b.server.lookupOwner(request, ownerRead{Action: "task", ID: id, Hint: lookupHint(args)})
			if reply.Failure != nil {
				return nil, b.lookupError(reply.Failure, id)
			}
			task = mapValue(reply.Value)
		}
		progress := mapValue(mapValue(task["_meta"])["io.gptadmin/taskProgress"])
		b.recordOrigin(firstString(progress, "target"), firstString(progress, "tool", "method"))
		if action != "cancel" && action != "update" {
			// A look is bounded by what is left of the wait and of the run. One
			// second is the least in which a node can answer at all.
			look, hold := min(b.server.cfg.DefaultTimeout, time.Until(b.deadline)-100*time.Millisecond), false
			if action == "wait" {
				if hold = left >= childNodeWait; hold {
					look = left
				} else {
					look = min(look, max(left, time.Second))
				}
			}
			task, reachable = b.followChildTask(request, task, hold, look)
		}
		return task, nil
	}
	if action == "cancel" {
		if _, rpcErr := b.server.mcpTaskGetForRequest(request, id, ""); rpcErr != nil && waitsElsewhere() == nil {
			// The record is held by another hub; it authorizes and cancels.
			result, rpcErr := b.server.taskControlAtOwner(request, id, lookupHint(args))
			if rpcErr != nil {
				return nil, b.fail("task_control_failed", firstString(mapValue(rpcErr), "message"), map[string]any{"taskId": id})
			}
			b.recordToolCall("hub", "tasks/cancel", "completed")
			return b.jsonValue(this, result), nil
		}
	}
	millis := 0
	if action == "wait" {
		millis = 30000
		if raw, ok := args["timeout_ms"]; ok {
			millis = intFromAny(raw)
			if millis < 0 {
				return nil, b.fail("invalid_arguments", "task wait timeout_ms must be >= 0", nil)
			}
			// Larger waits are clamped to what is left of this run (below),
			// not refused: the wait is bounded by the explicit exec run budget.
		}
	}
	budget := min(time.Duration(millis)*time.Millisecond, remaining-100*time.Millisecond)
	until := time.Now().Add(budget)
	task, readErr := read(budget)
	if readErr != nil {
		return nil, readErr
	}
	if action == "get" {
		b.recordToolCall("hub", "tasks/get", firstString(task, "status"))
		return b.jsonValue(this, scriptTaskView(task)), nil
	}
	if action == "result" {
		if status := firstString(task, "status"); status != "completed" && (status != "input_required" || task["result"] == nil) {
			return nil, b.fail("task_not_completed", "task result is available only after successful completion", map[string]any{"taskId": id, "status": task["status"]})
		}
		b.recordToolCall("hub", "tasks/result", "completed")
		return b.jsonValue(this, scriptTaskView(task)["result"]), nil
	}
	if action == "cancel" || action == "update" {
		// Reuse native mutation logic only after the native receipt authorization
		// above; knowing a task ID never grants control of another caller's task.
		var result, rpcErr any
		if waiting, child, tool, ok := waitingChildTask(task); ok && action == "update" {
			// A script is shown the questions with one complete call that
			// answers them, not the native keys that tasks/update takes.
			rpcErr = map[string]any{"message": "answer the questions of this task with result.next_call from mcp.tasks.get"}
		} else if ok {
			// The Hub job is over; what still works is the child.
			result = map[string]any{"resultType": "complete"}
			if _, failure := b.continueChildTask(request, child, tool, waiting.ID, "cancel", b.server.cfg.DefaultTimeout); failure != "" {
				rpcErr = map[string]any{"message": failure}
			}
		} else if action == "cancel" {
			result, rpcErr = b.server.mcpTaskCancelForRequest(request, id, "", nil)
		} else {
			result, rpcErr = b.server.mcpTaskUpdate(request, id, mapValue(args["inputResponses"]), "")
		}
		if rpcErr != nil {
			return nil, b.fail("task_control_failed", firstString(mapValue(rpcErr), "message"), map[string]any{"taskId": id})
		}
		b.recordToolCall("hub", "tasks/"+action, "completed")
		return b.jsonValue(this, result), nil
	}
	// A bounded, single connector wait performs protocol-cadenced reads inside
	// the server. It never resubmits the operation, consumes model turns, or
	// changes the command's own runtime deadline. Expiry returns the live Task.
	for shown, childLooks := 0, 0; firstString(task, "status") == "working" && reachable && time.Now().Before(until); {
		shown = b.server.forwardPartial(request, id, shown)
		delay := time.Duration(intFromAny(task["pollIntervalMs"])) * time.Millisecond
		if delay <= 0 {
			delay = time.Second
		}
		if _, _, _, waits := waitingChildTask(task); waits {
			// Every look is a job of the node, so they grow rarer.
			delay = max(delay, time.Second<<min(childLooks, 3))
			childLooks++
		}
		left := time.Until(until)
		if delay > left {
			break
		}
		timer := time.NewTimer(delay)
		select {
		case <-b.ctx.Done():
			timer.Stop()
			return b.jsonValue(this, waitedTaskView(task, lookupHint(args))), nil
		case <-timer.C:
		}
		task, readErr = read(time.Until(until))
		if readErr != nil {
			return nil, readErr
		}
	}
	b.recordToolCall("hub", "tasks/get", firstString(task, "status"))
	return b.jsonValue(this, waitedTaskView(task, lookupHint(args))), nil
}

// scriptTaskView gives a script the same value mcp.call would have returned
// for the task's tool, instead of the MCP CallToolResult whose text content
// repeats the whole Hub envelope as JSON (the same bytes 2-3 times).
func scriptTaskView(task map[string]any) map[string]any {
	result := mapValue(task["result"])
	envelope := mapValue(result["structuredContent"])
	if _, wrapped := envelope["response"]; !wrapped {
		return task
	}
	progress := mapValue(mapValue(task["_meta"])["io.gptadmin/taskProgress"])
	out := cloneMap(task)
	if firstString(task, "status") == "working" {
		delete(out, "result") // a child that still works, see followChildTask
		return out
	}
	value := codeModeUsableValueForTool(envelope, firstString(progress, "target"), firstString(progress, "tool", "method"))
	out["result"] = value
	if failed := mapValue(value); truthyAny(failed["isError"]) {
		// The shell transport completed, the child tool did not.
		out["ok"] = false
		out["error"] = childErrorText(failed)
	}
	return out
}

func childErrorText(value map[string]any) string {
	if text := firstString(value, "message", "error", "detail", "code"); text != "" {
		return text
	}
	if text, ok := soleTextContent(value["content"]); ok {
		return text
	}
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// continueChildTask asks the node about a waiting call. failure is empty when
// the child itself answered, or when there is no answer yet.
func (b *codeModeBridge) continueChildTask(r *http.Request, child, tool, id, ask string, timeout time.Duration) (answer map[string]any, failure string) {
	next := map[string]any{"id": id}
	if ask != "" {
		next[ask] = true
	}
	answer, status := b.dispatchMode(r, child, tool, map[string]any{childContinueArgument: next}, nil, timeout, "", false)
	switch state := firstString(answer, "status"); {
	case status < 400 && state == "completed" && answer["response"] != nil:
		return answer, childFailureText(childMCPResponse(answer))
	case status < 400 && (state == "running" || state == "queued"):
		return nil, "" // the node has not answered yet
	}
	for _, value := range []map[string]any{{"error": answer["error"]}, mapValue(answer["error"]), answer} {
		if failure = firstString(value, "error", "message", "detail", "code"); failure != "" {
			return answer, failure
		}
	}
	return answer, "the node did not answer"
}

// waitingChildTask finds in a finished Hub job a child call that is not over,
// with the address and the tool that take its continuation.
func waitingChildTask(task map[string]any) (waiting waitingChild, child, tool string, ok bool) {
	call := childMCPResponse(mapValue(mapValue(task["result"])["structuredContent"]))
	if waiting, ok = waitingChildCall(mapValue(call["result"])); !ok {
		return waiting, "", "", false
	}
	progress := mapValue(mapValue(task["_meta"])["io.gptadmin/taskProgress"])
	child, tool = scriptChildTarget(firstString(progress, "target"), firstString(progress, "tool", "method"), call)
	return waiting, child, tool, strings.HasPrefix(child, "mcp:") && tool != ""
}

// childNodeWait is a little more than the time a node itself waits for the work
// of a child before it answers "still working" (SHELLMCP_CHILD_TASK_WAIT_S).
const childNodeWait = 27 * time.Second

// followChildTask lets the Task of a script last as long as the child's own
// work: the Hub job ends already when the node says that the child goes on. With
// hold the node waits for the work, otherwise it only looks. The second result
// is false when asking again now would not help.
func (b *codeModeBridge) followChildTask(r *http.Request, task map[string]any, hold bool, timeout time.Duration) (map[string]any, bool) {
	waiting, child, tool, ok := waitingChildTask(task)
	if firstString(task, "status") != "completed" || !ok {
		return task, true
	}
	if b.readOnly {
		// Reading a Task is allowed in ro, and this look is a part of that read:
		// the node named the id itself and starts nothing. The caller's rights
		// on the child are checked as for any call.
		r = r.WithContext(context.WithValue(r.Context(), readOnlyExecContextKey{}, false))
	}
	ask := "peek"
	if hold {
		ask = ""
	}
	// Another node waits by its own setting, so only the request bounds it. The
	// margin lets the local path end by its own timeout first.
	ctx, done := context.WithTimeout(r.Context(), timeout+500*time.Millisecond)
	defer done()
	answer, failure := b.continueChildTask(r.WithContext(ctx), child, tool, waiting.ID, ask, timeout)
	out := cloneMap(task)
	final := strings.HasPrefix(failure, "mcp child: ")
	if !final && ctx.Err() != nil && b.ctx.Err() == nil {
		answer, failure = nil, "" // no answer in this time, which is not a failure
	}
	if final {
		// The node's words for the outcome of the work itself.
		delete(out, "result")
		out["status"], out["error"] = "failed", map[string]any{"code": -32000, "message": failure}
		return out, true
	}
	if failure != "" {
		waiting.Message = failure
	} else if answer != nil {
		out["result"] = map[string]any{"structuredContent": answer}
		if waiting, _, _, ok = waitingChildTask(out); !ok {
			return out, true
		}
	}
	out["status"] = waiting.Status
	if waiting.Message != "" {
		out["statusMessage"] = waiting.Message
	}
	return out, failure == ""
}
