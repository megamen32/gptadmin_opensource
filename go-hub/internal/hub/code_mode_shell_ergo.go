package hub

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
)

const shellHelperDescription = "Use mcp.sh(host,script,opts) or mcp.sh(host)`script ${value}` for bash -s via stdin, placing substitutions in unquoted shell word positions; opts: cwd, timeout (seconds; or timeout_s / timeout_ms), run_as_user. Use mcp.raw(x) to insert trusted Bash syntax verbatim."
const shellExecTimeoutNote = "timeout_ms was clamped to 60000 ms."

func shellWaitReceipt(response map[string]any) map[string]any {
	id := firstString(response, "job_id", "task_id")
	args := map[string]any{"taskId": id}
	for _, key := range []string{"owner_id", "owner_target", "owner_endpoint"} {
		if v := firstString(response, key); v != "" {
			args[key] = v
		}
	}
	encoded, _ := json.Marshal(args)
	return map[string]any{"status": "running", "job_id": id, "wait": map[string]any{"call": "mcp.tasks.wait", "args": args}, "next_step": "await mcp.tasks.wait(" + string(encoded) + ")"}
}

func (b *codeModeBridge) shellFailureDetail(target string, status int, detail string) string {
	detail = strings.Join(strings.Fields(detail), " ")
	if status != http.StatusNotFound || !strings.Contains(detail, "unknown shell server") {
		return detail + ". Inspect the shell receipt and target status with mcp.discover()."
	}
	if err := b.server.authorizePublicFacade(b.request, "discover", map[string]any{}); err != nil {
		return detail + ". Check the target with mcp.discover()."
	}
	result := mapValue(b.server.appsSDKCallRawForRequest(b.request, "discover", map[string]any{}))
	var online []string
	for _, item := range outputRows(result["servers"]) {
		row := mapValue(item)
		name, ok := strings.CutPrefix(firstString(row, "server_id"), "shell:")
		if ok && row["status"] == "online" && profileAllowsTarget(b.request, "shell:"+name) {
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
