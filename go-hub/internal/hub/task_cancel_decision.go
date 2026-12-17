package hub

import (
	"errors"
	"strings"
)

type taskCancelState struct {
	Revision int64
	Status   string
	Method   string
	Shell    bool
}

func taskCancellationPrecondition(state taskCancelState, expected *int64) map[string]any {
	if expected == nil {
		return nil
	}
	if state.Revision != *expected {
		return map[string]any{"code": -32000, "message": "task revision changed", "data": map[string]any{"reason_code": "task_revision_changed"}}
	}
	cancellable := state.Shell && !taskTerminal(state.Status) || !state.Shell && state.Method != "task/group" && (state.Status == "queued" || state.Status == "queued_offline")
	if !cancellable {
		return map[string]any{"code": -32000, "message": "task is not cancellable", "data": map[string]any{"reason_code": "task_not_cancellable"}}
	}
	return nil
}
func taskCancelPersistenceRPCError(err error, conditional bool) map[string]any {
	if conditional && errors.Is(err, errTaskConflict) {
		return map[string]any{"code": -32000, "message": "task revision changed", "data": map[string]any{"reason_code": "task_revision_changed"}}
	}
	return taskPersistenceRPCError(err)
}

// Executor deliveries have no SQLite revision. Their one-way dispatch
// phases fence a stale admin action without creating a ledger row.
func shellCancelRevision(j *shellJob) int64 {
	if j.Revision != 0 || !strings.HasSuffix(j.ID, historySuffix(j.Server)) {
		return j.Revision
	}
	switch j.Status {
	case "input_required":
		return 1
	case "queued", "queued_offline":
		return 2
	case "dispatching":
		return 3
	case "running":
		return 4
	}
	return 0
}

func (s *Server) taskCancelStateLocked(id string) taskCancelState {
	if j := s.shellJobs[id]; j != nil {
		return taskCancelState{Revision: shellCancelRevision(j), Status: j.Status, Shell: true}
	}
	if j := s.relayJobs[id]; j != nil {
		return taskCancelState{Revision: j.Revision, Status: j.Status, Method: j.Method}
	}
	return taskCancelState{}
}
func cancellationAcknowledgedAt(status string, started, previous, observed float64) float64 {
	if status == "cancelled" && started > 0 && observed > previous {
		return observed
	}
	return previous
}
