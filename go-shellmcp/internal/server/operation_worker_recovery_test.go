package server

import "testing"

func TestWorkerRecoveryRequiresOriginalInvocation(t *testing.T) {
	id := workerRunIdentity{Operation: "op", Job: "job", Unit: "example.service", Boot: "before", Invocation: "inv-1"}
	reused := id
	reused.Invocation = "inv-2"
	wrongJob := id
	wrongJob.Job = "wrong"
	incomplete := id
	incomplete.Invocation = ""
	for _, tc := range []struct {
		name     string
		original workerRunIdentity
		obs      workerSnapshot
		boot     string
		want     workerRecovery
	}{
		{"terminal survives reboot", id, workerSnapshot{Terminal: id}, "after", workerReplayTerminal},
		{"terminal takes precedence", id, workerSnapshot{Terminal: id, Running: id, Active: true}, "before", workerReplayTerminal},
		{"provably running", id, workerSnapshot{Running: id, Active: true}, "before", workerAwaitRunning},
		{"reused unit is not old invocation", id, workerSnapshot{Running: reused, Active: true}, "before", workerOutcomeUnknown},
		{"prior boot cannot still be running", id, workerSnapshot{Running: id, Active: true}, "after", workerOutcomeUnknown},
		{"dead without result", id, workerSnapshot{Running: id}, "before", workerOutcomeUnknown},
		{"copied receipt cannot change job", id, workerSnapshot{Terminal: wrongJob}, "before", workerOutcomeUnknown},
		{"malformed receipt cannot block live run", id, workerSnapshot{Terminal: wrongJob, Running: id, Active: true}, "before", workerAwaitRunning},
		{"launch unproven", incomplete, workerSnapshot{Terminal: incomplete, Running: incomplete, Active: true}, "before", workerOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := decideWorkerRecovery(tc.original, tc.obs, tc.boot); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
