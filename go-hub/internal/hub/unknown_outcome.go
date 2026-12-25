package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

const outcomeUnknownCode = "task_outcome_unknown"

// An answer that cannot say whether a command ran must not leave the model to
// choose between "send it again" and "assume it worked". It gets one ready call
// that only reads, and the reason not to repeat the command.
const (
	outcomeUnknownAction   = "It is unknown whether this command ran. Do not send it again: that could run it a second time. Check its effect on the target first."
	outcomeUnknownLookup   = outcomeUnknownAction + " next_call reads the saved record and runs nothing."
	deliveryUnknownMessage = "The Hub did not confirm this call, so it is unknown whether it ran. Do not send it again before you check. next_call lists your latest tasks with target, tool and start time, and runs nothing. If the call is not in the list, that does not prove it did not run: check its effect on the target."
	taskStillRunning       = "Still running, not finished. Do not start it again. To keep waiting, make next_call."
)

func readCall(code string) map[string]any {
	return map[string]any{"name": "ro", "arguments": map[string]any{"code": code}}
}

// outcomeUnknown recognizes the code wherever an executor, a child MCP or a peer
// put it: a refusal that names executed:false is a known outcome.
func outcomeUnknown(response map[string]any, detail string) bool {
	if response["executed"] == false {
		return false
	}
	return response["outcome"] == "unknown" || strings.Contains(detail, outcomeUnknownCode) ||
		strings.Contains(firstString(response, "error"), outcomeUnknownCode) ||
		strings.Contains(firstString(mapValue(response["error"]), "code"), outcomeUnknownCode)
}

// ownerHintArgs names the node that holds the record: without it a Hub does not
// find a record kept by another one.
func ownerHintArgs(hint ownerHint) map[string]any {
	args := map[string]any{}
	for key, value := range map[string]string{"owner_id": hint.OwnerID, "owner_target": hint.OwnerTarget, "owner_endpoint": hint.OwnerEndpoint} {
		if value != "" {
			args[key] = value
		}
	}
	return args
}

// failedNextStep is the one place that tells the model what to do after a failure.
func failedNextStep(failed map[string]any) map[string]any {
	out := cloneMap(failed)
	if !outcomeUnknown(failed, "") {
		out["next_action"] = "Inspect the error and any job receipt. Use discover for the target and schema for exact tool arguments before another call."
		return out
	}
	out["next_action"] = outcomeUnknownAction
	receipt := mapValue(mapValue(failed["error"])["receipt"])
	if id := firstString(receipt, "job_id"); id != "" {
		quoted, _ := json.Marshal(id)
		args := string(quoted)
		if owner := ownerHintArgs(lookupHint(receipt)); len(owner) > 0 {
			encoded, _ := json.Marshal(owner)
			args += "," + string(encoded)
		}
		out["next_action"], out["next_call"] = outcomeUnknownLookup, readCall("return await mcp.tasks.get("+args+")")
	}
	return out
}

// waitedTaskView is the answer of mcp.tasks.wait.
func waitedTaskView(task map[string]any, hint ownerHint) map[string]any {
	out := scriptTaskView(task)
	switch firstString(out, "status") {
	case "working":
		args := ownerHintArgs(hint)
		args["taskId"] = firstString(out, "taskId")
		encoded, _ := json.Marshal(args)
		out = cloneMap(out)
		out["next_action"], out["next_call"] = taskStillRunning, readCall("return await mcp.tasks.wait("+string(encoded)+")")
	case "failed":
		if failure := mapValue(out["error"]); outcomeUnknown(map[string]any{"error": failure["data"]}, "") {
			out = cloneMap(out)
			out["next_action"] = outcomeUnknownAction
		}
	}
	return out
}

// maxTrackedMCPBody bounds the copy of a forwarded MCP call kept to answer it.
const maxTrackedMCPBody = 1 << 20

// writeUnconfirmedToolCall answers a tools/call whose delivery to the Hub was not
// confirmed. MCP clients drop the body of an HTTP error, so the model would see
// only "Bad Gateway"; a tool result reaches it. Any other request returns false.
func writeUnconfirmedToolCall(w http.ResponseWriter, body []byte, payload map[string]any) bool {
	var call struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(body, &call) != nil || call.Method != "tools/call" || len(call.ID) == 0 || bytes.Equal(call.ID, []byte("null")) {
		return false
	}
	result := cloneMap(payload)
	delete(result, "detail")
	result["status"] = "failed"
	result["error"] = map[string]any{"code": outcomeUnknownCode, "message": firstString(payload, "detail")}
	result["next_action"], result["next_call"] = deliveryUnknownMessage, readCall("return await mcp.tasks.list({limit:10})")
	answer := mcpToolResult(result)
	answer["isError"] = true
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": answer})
	return true
}
