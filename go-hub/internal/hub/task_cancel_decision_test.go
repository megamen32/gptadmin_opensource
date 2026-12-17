package hub

import (
	"errors"
	"fmt"
	"testing"
)

func TestActiveRouteCancellationFencesStalePage(t *testing.T) {
	j := &shellJob{ID: "job-" + historySuffix("runner"), Server: "runner", Status: "queued"}
	queued := shellCancelRevision(j)
	j.Status = "running"
	running := shellCancelRevision(j)
	if queued <= 0 || running <= queued || j.Revision != 0 {
		t.Fatal("route transitions must fence earlier pages independently of SQLite")
	}
	if taskCancellationPrecondition(taskCancelState{Revision: running, Status: j.Status, Shell: true}, &queued) == nil {
		t.Fatal("accepted queued-page cancellation after dispatch")
	}
	j.Status = "cancelled"
	if shellCancelRevision(j) == running {
		t.Fatal("stale running revision survived cancellation")
	}
}

func TestConditionalCancellationDecision(t *testing.T) {
	rev := int64(4)
	for _, tc := range []struct {
		name     string
		state    taskCancelState
		expected *int64
		reason   string
	}{
		{"shell", taskCancelState{4, "running", "", true}, &rev, ""},
		{"changed", taskCancelState{5, "running", "", true}, &rev, "task_revision_changed"},
		{"finished", taskCancelState{4, "completed", "", true}, &rev, "task_not_cancellable"},
		{"relay started", taskCancelState{4, "running", "tools/call", false}, &rev, "task_not_cancellable"},
		{"relay queued", taskCancelState{4, "queued", "tools/call", false}, &rev, ""},
		{"group", taskCancelState{4, "queued", "task/group", false}, &rev, "task_not_cancellable"},
		{"legacy", taskCancelState{5, "completed", "", true}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := taskCancellationPrecondition(tc.state, tc.expected)
			if reason := firstString(mapValue(got["data"]), "reason_code"); reason != tc.reason {
				t.Fatalf("got %q want %q", reason, tc.reason)
			}
		})
	}
	for _, tc := range []struct {
		err         error
		conditional bool
		reason      string
	}{
		{fmt.Errorf("wrapped: %w", errTaskConflict), true, "task_revision_changed"},
		{errTaskConflict, false, ""}, {errors.New("storage unavailable"), true, ""},
	} {
		got := taskCancelPersistenceRPCError(tc.err, tc.conditional)
		if reason := firstString(mapValue(got["data"]), "reason_code"); reason != tc.reason {
			t.Fatalf("error classification %q want %q", reason, tc.reason)
		}
	}
}
func TestCancellationAcknowledgementTimeDecision(t *testing.T) {
	for _, tc := range []struct {
		status                          string
		start, previous, observed, want float64
	}{
		{"cancelled", 10, 20, 30, 30}, {"cancelled", 0, 20, 30, 20}, {"completed", 10, 20, 30, 20}, {"cancelled", 10, 20, 19, 20},
	} {
		if got := cancellationAcknowledgedAt(tc.status, tc.start, tc.previous, tc.observed); got != tc.want {
			t.Fatalf("%+v got %v", tc, got)
		}
	}
}
