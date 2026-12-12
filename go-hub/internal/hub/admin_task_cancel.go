package hub

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

func (s *Server) adminTaskOperator(r *http.Request) bool {
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	_, bound := AccessProfileFromRequest(r)
	return len(claims) == 0 || !bound && s.requestHasAdminRole(r)
}
func (s *Server) adminTaskCancel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, 405, map[string]any{"detail": "use POST"})
		return
	}
	if !s.adminTaskOperator(r) {
		writeJSON(w, 403, map[string]any{"detail": "owner task management requires unscoped administrator access"})
		return
	}
	if cookieAdminSessionPresent(r, s) && !sameOriginAdminMutation(r, adminRequestOrigin(r)) {
		writeJSON(w, 403, map[string]any{"detail": "same-origin admin request required"})
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/api/tasks/"), "/cancel")
	if id == "" || len(id) > 256 || strings.ContainsAny(id, "/\\\x00\r\n") || strings.TrimSpace(id) != id {
		writeJSON(w, 400, map[string]any{"detail": "invalid task id"})
		return
	}
	var input struct {
		ExpectedRevision *int64 `json:"expected_revision"`
		Confirm          bool   `json:"confirm"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, 400, map[string]any{"detail": "invalid cancellation request"})
		return
	}
	if decoder.Decode(new(any)) != io.EOF || !input.Confirm || input.ExpectedRevision == nil || *input.ExpectedRevision < 1 {
		writeJSON(w, 400, map[string]any{"detail": "confirm and expected_revision are required"})
		return
	}
	// The existing Tasks mutation owns fencing, durable controls, revision CAS,
	// rollback on a failed commit and worker acknowledgement. No second queue.
	_, failure := s.mcpTaskCancelAtRevision(id, "", input.ExpectedRevision)
	if failure != nil {
		rpc := mapValue(failure)
		data := mapValue(rpc["data"])
		status := 503
		switch firstString(data, "reason_code") {
		case "task_revision_changed":
			status = 412
		case "task_not_cancellable":
			status = 409
		}
		if intFromAny(rpc["code"]) == -32602 {
			status = 404
		}
		detail := "cancellation could not be confirmed; refresh the original task"
		if status == 412 {
			detail = "task changed; refresh its state before cancelling"
		}
		if status == 409 {
			detail = "task cannot be cancelled in its current state"
		}
		if status == 404 {
			detail = "task unavailable"
		}
		writeJSON(w, status, map[string]any{"detail": detail, "reason_code": firstString(data, "reason_code")})
		return
	}
	rows, _, _, err := s.compactTaskPage(r.Context(), compactTaskQuery{ID: id, Bucket: "all", Limit: 1})
	if err != nil || len(rows) != 1 {
		writeJSON(w, 503, map[string]any{"detail": "cancel result is temporarily unavailable; refresh the original task"})
		return
	}
	out := compactTaskSummary(rows[0], nowFloat())
	status := 200
	if rows[0].Status == "cancel_requested" {
		status = 202
	}
	out["audit_status"] = "available"
	if err := s.appendAccessOperation(map[string]any{"actor": s.actorForRequest(r), "action": "task_cancel", "target": rows[0].Target, "task_id": id, "status": rows[0].Status, "http_status": status}); err != nil {
		out["audit_status"] = "unavailable"
	}
	writeJSON(w, status, out)
}
