package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"

	operation "github.com/megamen32/gptadmin/go-shellmcp/sdk/operation/v1"
)

const nativeReceiptPrefix = operation.ReceiptPrefix

func (s *Server) nativeReceiptResource(r *http.Request, target, uri string) map[string]any {
	status := "unknown"
	if s.nativeReceiptTerminal(r, target, uri) {
		status = "terminal"
	}
	return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/plain", "text": status}}}
}

// Read the original owner's committed receipt only. The routing key is not a
// command commitment: even another pending row for that key is ambiguous.
func (s *Server) nativeReceiptRow(ctx context.Context, key string) (persistedShellTask, bool) {
	var job persistedShellTask
	err := s.withTaskReadDatabaseContext(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT key,done,
			json_remove(payload,'$.result','$.sealed_pending','$.sealed_receipt_redaction'),
			json_extract(payload,'$.result.returncode'), json_extract(payload,'$.result.duration_ms'),
			json_type(payload,'$.result.returncode')='integer' AND json_type(payload,'$.result.duration_ms')='integer'
			AND json_type(payload,'$.result.error') IS NULL AND json_type(payload,'$.sealed_pending') IS NULL
			AND json_type(payload,'$.sealed_native_receipt')='object'
			FROM task_records WHERE kind='shell' AND json_extract(payload,'$.request_key')=? LIMIT 2`, key)
		if err != nil {
			return err
		}
		defer rows.Close()
		var id string
		var done float64
		var code, duration int64
		var data []byte
		var clean bool
		if !rows.Next() || rows.Scan(&id, &done, &data, &code, &duration, &clean) != nil || rows.Next() ||
			!clean || rejectDuplicateJSONKeys(data) != nil || json.Unmarshal(data, &job) != nil || job.ID != id || job.DoneAt != done {
			return sql.ErrNoRows
		}
		job.Result = map[string]any{"returncode": code, "duration_ms": duration}
		return rows.Err()
	})
	return job, err == nil && job.ID != "" && job.RequestKey == key && job.ToolName == "shell_exec" &&
		job.Status == "completed" && job.StartedAt > 0 && job.DoneAt >= job.StartedAt && job.Error == nil &&
		job.Caller != nil && job.Caller.Process.valid() && job.SequenceAdmissionSelector != ""
}

func (s *Server) nativeReceiptTerminal(r *http.Request, target, uri string) bool {
	id, seq, ok := operation.ReceiptLookup(uri)
	caller := taskCallerFromRequest(r)
	if !ok || caller == nil || offlineShellMCP(r) || !profileAllowsTargetTool(r, target, "shell_exec") {
		return false
	}
	s.mu.Lock()
	machine := s.taskMachineIdentityLocked(target)
	s.mu.Unlock()
	meta := map[string]any{"com.gptadmin/operationID": id, nativeOperationSequenceField: seq}
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	binding, err := nativeOperationSequence(meta, claims, s.cfg.OperationSequenceV1, target, machine)
	if err != nil {
		return false
	}
	job, ok := s.nativeReceiptRow(r.Context(), binding.operation)
	if !ok || job.MachineID != machine ||
		job.ReceiptTarget != target || job.Server != strings.TrimPrefix(target, "shell:") ||
		!sameTaskCaller(caller, job.Caller) || s.authorizeTaskReceipt(r, job.Caller, nil) != nil {
		return false
	}
	// Native v1 has only literal argv, no action or harness policy fields.
	evidence, ok := s.openNativeReceipt(job, job.NativeReceiptSealed, true)
	if !ok || evidence.URI != uri || authorizeToolAction(r, target, "shell_exec", nil) != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.membershipMu.Lock()
	defer s.membershipMu.Unlock()
	now := nowFloat()
	return job.DoneAt <= now && job.DoneAt+float64(3600*s.hubSettingIntLocked("completed_job_retention_hours")) > now &&
		s.sequenceExecutorIdentityBothLocked(target, machine) == machine &&
		s.nativeRouteBothLocked(evidence.Domain, evidence.Executor, job.SequenceAdmissionSelector, target, machine, caller)
}
