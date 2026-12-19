package hub

import (
	"strings"
	"testing"
)

func TestPollOnlyChildControlDecisionSurvivesRecordRefresh(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	for _, tc := range []struct {
		id       string
		pollOnly bool
	}{
		{id: "bridged", pollOnly: true},
		{id: "ordinary"},
	} {
		job := &shellJob{
			ID: tc.id, Server: "host", ToolName: "mcp_call", ReceiptTarget: "mcp:shell:host:child",
			ChildTaskPollOnly: tc.pollOnly, Status: "running", CreatedAt: nowFloat() - 3, StartedAt: nowFloat() - 2,
		}
		s.shellJobs[job.ID] = job
		if err := s.saveTaskStateLocked(job.ID); err != nil {
			t.Fatal(err)
		}
		delete(s.shellJobs, job.ID)
		result, failure := s.mcpTaskCancel(job.ID, job.ReceiptTarget)
		if tc.pollOnly {
			if failure == nil || result != nil || !strings.Contains(firstString(mapValue(failure), "message"), "not supported for bridged child Tasks") {
				t.Fatalf("restored child Job falsely acknowledged cancellation: %v %v", result, failure)
			}
			if j := s.shellJobs[job.ID]; j == nil || j.Status != "running" || len(s.shellControls["host"]) != 0 {
				t.Fatal("refusal changed the original Job or queued cancellation")
			}
			s.expireRequestLocked(job.ID)
			if j := s.shellJobs[job.ID]; j.Status != "failed" || firstString(mapValue(j.Error), "code") != "child_task_outcome_unknown" {
				t.Fatalf("local expiry claimed cancellation rather than unknown outcome: %+v", j)
			}
		} else if failure != nil || firstString(mapValue(result), "resultType") != "complete" || len(s.shellControls["host"]) != 1 {
			t.Fatalf("ordinary Job lost cancellation: %v %v %+v", result, failure, s.shellControls)
		}
	}
}
