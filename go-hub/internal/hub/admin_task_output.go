package hub

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

const adminOutputChunkLimit = 32 * 1024

type adminTaskOutputInput struct {
	Stream     string `json:"stream"`
	Action     string `json:"action"`
	TransferID string `json:"transfer_id,omitempty"`
	Offset     int64  `json:"offset,omitempty"`
	MaxBytes   int64  `json:"max_bytes,omitempty"`
}
type taskOutputMachineKey struct{}

func validTaskOutputInput(input adminTaskOutputInput) bool {
	if !oneOf(input.Stream, "stdout", "stderr") || !oneOf(input.Action, "download_begin", "download_chunk", "download_abort") ||
		input.Offset < 0 || input.MaxBytes < 0 || input.MaxBytes > adminOutputChunkLimit ||
		len(input.TransferID) > 256 || strings.ContainsAny(input.TransferID, "/\\\x00\r\n ") {
		return false
	}
	if input.Action == "download_begin" {
		return input.TransferID == "" && input.Offset == 0 && input.MaxBytes == 0
	}
	return input.TransferID != "" && (input.Action == "download_chunk" || input.Offset == 0 && input.MaxBytes == 0)
}
func taskOutputFile(result any, stream string) string {
	if !oneOf(stream, "stdout", "stderr") {
		return ""
	}
	queue := []map[string]any{mapValue(result)}
	for n := 0; len(queue) > 0 && n < 32; n++ {
		item := queue[0]
		queue = queue[1:]
		if item["_spilled"] == true {
			p := firstString(item, stream+"_path")
			drive := len(p) > 2 && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) && p[1] == ':' && (p[2] == '/' || p[2] == '\\')
			if p != "" && len(p) <= 4096 && !strings.ContainsAny(p, "\x00\r\n") && (strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\\`) || drive) {
				return p
			}
		}
		for _, key := range []string{"response", "structuredContent", "result"} {
			if child, ok := item[key].(map[string]any); ok {
				queue = append(queue, child)
			}
		}
	}
	return ""
}
func taskOutputFileTarget(machineID string, rows []map[string]any, targets map[string]string) string {
	if machineID == "" {
		return ""
	}
	for _, row := range rows {
		shell := firstString(row, "primary_target")
		if firstString(row, "machine_id") != machineID || row["identity_verified"] != true || row["primary_available"] != true || !strings.HasPrefix(shell, "shell:") {
			continue
		}
		target := "file:" + strings.TrimPrefix(shell, "shell:")
		if targets[target] == machineID {
			return target
		}
	}
	return ""
}

// Once admitted, a file transfer keeps its physical machine even if its route
// name is reused. Old receipts without a recorded identity retain legacy rules.
func fileTransferMachineMatches(tool, recorded, current string) bool {
	return tool != "file_transfer" || recorded == "" || recorded == current
}

func (s *Server) adminTaskOutput(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, 405, map[string]any{"detail": "use POST"})
		return
	}
	if !s.adminTaskOperator(r) {
		writeJSON(w, 403, map[string]any{"detail": "task output requires unscoped administrator access"})
		return
	}
	if cookieAdminSessionPresent(r, s) && !sameOriginAdminMutation(r, adminRequestOrigin(r)) {
		writeJSON(w, 403, map[string]any{"detail": "same-origin admin request required"})
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/api/tasks/"), "/output")
	if id == "" || len(id) > 256 || strings.ContainsAny(id, "/\\\x00\r\n") || strings.TrimSpace(id) != id {
		writeJSON(w, 400, map[string]any{"detail": "invalid task id"})
		return
	}
	var input adminTaskOutputInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, 400, map[string]any{"detail": "invalid output request"})
		return
	}
	if decoder.Decode(new(any)) != io.EOF || !validTaskOutputInput(input) {
		writeJSON(w, 400, map[string]any{"detail": "invalid output request"})
		return
	}
	var path, machineID string
	var data []byte
	var failure any
	if clientHistoryID(id) && len(s.historySources(r, id)) > 0 {
		s.protectedReadMu.Lock()
		defer s.protectedReadMu.Unlock()
		if job, complete := s.clientHistoryTask(r, id, ""); job != nil && job.ToolName == "shell_exec" {
			path, machineID = taskOutputFile(job.Result, input.Stream), job.MachineID
			data = job.historyStreams[input.Stream]
			if strings.HasPrefix(path, protectedOutputPrefix) && data == nil {
				failure = readOffline.rpc()
			}
		} else if !complete {
			failure = readOffline.rpc()
		}
	} else if _, failure = s.mcpTaskGetForRequest(r, id, ""); failure == nil {
		s.mu.Lock()
		if job := s.shellJobs[id]; job != nil && job.ToolName == "shell_exec" {
			path, machineID = taskOutputFile(job.Result, input.Stream), job.MachineID
		}
		s.mu.Unlock()
	}
	if failure != nil {
		status := 503
		if intFromAny(mapValue(failure)["code"]) == -32602 {
			status = 404
		}
		writeJSON(w, status, map[string]any{"detail": "task output is unavailable"})
		return
	}
	if path == "" {
		writeJSON(w, 404, map[string]any{"detail": "this task has no stored file for the selected output"})
		return
	}
	observations, registered := s.adminMachineObservations()
	rows, targets := projectAdminMachines(observations, registered, nowFloat())
	target := taskOutputFileTarget(machineID, rows, targets)
	if target == "" {
		writeJSON(w, 409, map[string]any{"detail": "the original task machine cannot be verified; refresh its registration"})
		return
	}
	if strings.HasPrefix(path, protectedOutputPrefix) {
		if data != nil {
			writeProtectedChunk(w, input, strings.TrimPrefix(path, protectedOutputPrefix), data)
			return
		}
		s.serveProtectedOutput(w, id, input, strings.TrimPrefix(path, protectedOutputPrefix))
		return
	}
	args := map[string]any{"action": input.Action, "path": path}
	if input.TransferID != "" {
		args["transfer_id"] = input.TransferID
	}
	if input.Action == "download_chunk" {
		args["offset"] = input.Offset
		limit := input.MaxBytes
		if limit == 0 {
			limit = adminOutputChunkLimit
		}
		args["max_bytes"] = limit
	}
	request := nonAgentWorkflow(r)
	request = request.WithContext(context.WithValue(request.Context(), taskOutputMachineKey{}, machineID))
	// The normal dispatcher retains authorization, drain admission, executor
	// capabilities, auditing, and durable task receipts. No new file channel.
	result, status := s.executeMCPTool(request, target, "file_transfer", args, false, s.cfg.ActionSyncWait, "")
	writeJSON(w, status, result)
}
