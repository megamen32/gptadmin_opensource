package hub

import "errors"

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
func (s *Server) taskCancelStateLocked(id string) taskCancelState {
	if j := s.shellJobs[id]; j != nil {
		return taskCancelState{Revision: j.Revision, Status: j.Status, Shell: true}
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
