package hub

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
)

const shellScriptArgsJS = `["bash","-c","IFS= read -r -d \"\" __gptadmin_source || :; eval -- \"unset __gptadmin_source\n$__gptadmin_source\" </dev/null"]`

const shellHelperDescription = "Use mcp.sh(host,script,opts) or mcp.sh(host)`script ${value}` for Bash scripts with source transported separately and command stdin initially at EOF, placing substitutions in unquoted shell word positions; opts: cwd, timeout (seconds; or timeout_s / timeout_ms), run_as_user. Use mcp.raw(x) to insert trusted Bash syntax verbatim."

func shellWaitReceipt(response map[string]any) map[string]any {
	return codeModeRunningReceipt(response, "shell:host", "shell_exec")
}

func codeModeRunningReceipt(response map[string]any, target, tool string) map[string]any {
	receipt := codeModeRunningHandle(response, target)
	if note, ok := response["repeated_call"]; ok {
		receipt["repeated_call"] = note
	}
	if partial, ok := response["partial"]; ok {
		receipt["partial"] = partial
	}
	return receipt
}

func codeModeRunningHandle(response map[string]any, target string) map[string]any {
	id := firstString(response, "job_id", "task_id")
	if id == "" {
		return map[string]any{"status": "running", "next_action": "Read the returned job or task handle."}
	}
	if strings.HasPrefix(target, "shell:") || strings.HasPrefix(target, "mcp:") {
		args := map[string]any{"taskId": id}
		for _, key := range []string{"owner_id", "owner_target", "owner_endpoint"} {
			if v := firstString(response, key); v != "" {
				args[key] = v
			}
		}
		encoded, _ := json.Marshal(args)
		next := "await mcp.tasks.wait(" + string(encoded) + ")"
		return map[string]any{"status": "running", "job_id": id, "task_id": id, "wait": map[string]any{"call": "mcp.tasks.wait", "args": args}, "next_action": next, "next_step": next}
	}
	args := map[string]any{"id": id}
	encoded, _ := json.Marshal(args)
	next := "await mcp.job(" + string(encoded) + ")"
	return map[string]any{"status": "running", "job_id": id, "job": map[string]any{"call": "mcp.job", "args": args}, "next_action": next, "next_step": next}
}

func (b *codeModeBridge) shellFailureDetail(target string, status int, detail string) string {
	detail = strings.Join(strings.Fields(detail), " ")
	if status != http.StatusNotFound || !strings.Contains(detail, "unknown shell server") {
		return detail + ". Inspect the shell receipt and target status with mcp.discover()."
	}
	request, err := b.currentRequest()
	if err != nil || b.server.authorizePublicFacade(request, "discover", map[string]any{}) != nil {
		return detail + ". Check the target with mcp.discover()."
	}
	result := mapValue(b.server.appsSDKCallRawForRequest(request, "discover", map[string]any{}))
	var online []string
	for _, item := range outputRows(result["servers"]) {
		row := mapValue(item)
		name, ok := strings.CutPrefix(firstString(row, "server_id"), "shell:")
		if ok && row["status"] == "online" && profileAllowsTarget(request, "shell:"+name) {
			online = append(online, name)
		}
	}
	sort.Strings(online)
	type match struct {
		name     string
		distance int
	}
	matches := make([]match, 0, len(online))
	for _, name := range online {
		matches = append(matches, match{name, shellNameDistance(strings.TrimPrefix(target, "shell:"), name)})
	}
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].distance < matches[j].distance })
	var suggestions []string
	for _, m := range matches[:min(3, len(matches))] {
		suggestions = append(suggestions, m.name)
	}
	if len(online) == 0 {
		return detail + ". No online shell hosts visible. Check mcp.discover()."
	}
	return detail + ". Try " + strings.Join(suggestions, ", ") + ". All online shell hosts: " + strings.Join(online, ", ") + ". Refresh with mcp.discover()."
}

func shellNameDistance(a, b string) int {
	left, right := []rune(a), []rune(b)
	row := make([]int, len(right)+1)
	for j := range row {
		row[j] = j
	}
	for i, x := range left {
		diagonal := row[0]
		row[0] = i + 1
		for j, y := range right {
			above := row[j+1]
			cost := 0
			if x != y {
				cost = 1
			}
			row[j+1] = min(above+1, row[j]+1, diagonal+cost)
			diagonal = above
		}
	}
	return row[len(right)]
}
