package hub

import "testing"

func TestServesExecutorQueues(t *testing.T) {
	if !servesExecutorQueues(executorAuthority{StandaloneWriter: true}) {
		t.Fatal("standalone writer must serve authenticated member queues")
	}
	if servesExecutorQueues(executorAuthority{Ordered: true, StandaloneWriter: true}) {
		t.Fatal("ordered follower must not serve member queues even with a static writer configuration")
	}
	for _, tc := range []struct {
		name        string
		raft        bool
		ordered     bool
		coordinator bool
		want        bool
	}{
		{"standalone hub", false, false, false, false},
		{"raft leader", true, false, false, true},
		{"ordered reader", false, true, false, false},
		{"ordered coordinator", false, true, true, true},
		{"ordered node with no coordinator named", false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := servesExecutorQueues(executorAuthority{Raft: tc.raft, Ordered: tc.ordered, Coordinator: tc.coordinator})
			if got != tc.want {
				t.Fatalf("servesExecutorQueues() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLocalExecutorSharesQueue(t *testing.T) {
	for _, tc := range []struct {
		name, localID, ownerNodeID, executorID string
		voter, want                            bool
	}{
		{"this hub is the member", "n1", "n1", "exec-1", false, true},
		{"voter row never borrows the executor uuid", "n1", "exec-1", "exec-1", true, false},
		{"another member owns the name", "n1", "n2", "exec-1", false, false},
		{"hub outside both mesh modes", "", "n1", "exec-1", false, false},
		{"voter row needs the hub itself", "n1", "exec-1", "exec-1", false, true},
		{"voter row of another uuid", "n1", "exec-2", "exec-1", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := localExecutorSharesQueue(tc.localID, tc.ownerNodeID, tc.executorID, tc.voter)
			if got != tc.want {
				t.Fatalf("localExecutorSharesQueue() = %v, want %v", got, tc.want)
			}
		})
	}
}
