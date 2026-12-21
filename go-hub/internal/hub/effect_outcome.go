package hub

import (
	"database/sql"
	"encoding/json"
	"net/http"
)

// classifyNativeEffectReceipt consumes only a locally retained authenticated
// executor receipt. No caller path, hash, command, or child annotation is evidence.
func classifyNativeEffectReceipt(job persistedShellTask) string {
	if job.ToolName != "file_transfer" || job.DoneAt <= 0 {
		return "unknown"
	}
	if job.Status == "failed" && job.StartedAt == 0 {
		refusal := mapValue(job.Error)
		if refusal["executed"] == false && firstString(refusal, "code") == "durable_offer_too_large" {
			return "not_completed"
		}
	}
	result := mapValue(job.Result)
	if job.Status != "completed" || job.StartedAt <= 0 || job.Error != nil || result["error"] != nil || result["isError"] == true {
		return "unknown"
	}
	content := mapValue(result["structuredContent"])
	transfer := mapValue(content["transfer"])
	for _, part := range []map[string]any{result, content, transfer} {
		if part["error"] != nil || part["conflict"] == true || part["status"] == "conflict" || part["aborted"] == true {
			return "unknown"
		}
	}
	if content["effect_receipt"] == "native_file_commit/v1" && transfer["completed"] == true &&
		(transfer["direction"] == nil || transfer["direction"] == "upload") {
		return "completed"
	}
	return "unknown"
}

func (s *Server) verifyNativeEffectOutcome(r *http.Request, args map[string]any) map[string]any {
	unknown := map[string]any{"status": "completed", "effect_outcome": "unknown"}
	caller := taskCallerFromRequest(r)
	if caller == nil || (caller.ConnectionID == "" && caller.TokenID == "") || args["ack"] == true || offlineShellMCP(r) {
		return unknown
	}
	q := ownerRead{Action: "job", ID: firstString(args, "id", "job_id"), Hint: lookupHint(args)}
	if q.validate() != nil || !q.Hint.matches(s.localLookupPeer()) {
		return unknown
	}
	var job persistedShellTask
	// No repair/migration, peer lookup or executor call. Payloads larger than the
	// supported bounded evidence envelope are not read or classified.
	err := s.withTaskReadDatabaseContext(r.Context(), func(tx *sql.Tx) error {
		var payload []byte
		if e := tx.QueryRowContext(r.Context(), "SELECT payload FROM task_records WHERE kind='shell' AND key=? AND length(payload)<=?", q.ID, 32<<10).Scan(&payload); e != nil {
			return e
		}
		return json.Unmarshal(payload, &job)
	})
	if err != nil || job.ID != q.ID || !sameTaskCaller(caller, job.Caller) || (job.ReceiptTarget != "" && !profileAllowsTarget(r, job.ReceiptTarget)) || s.authorizeTaskReceipt(r, job.Caller, nil) != nil {
		return unknown
	}
	return map[string]any{"status": "completed", "effect_outcome": classifyNativeEffectReceipt(job)}
}
