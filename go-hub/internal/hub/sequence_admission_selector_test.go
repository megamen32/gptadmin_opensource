package hub

import "testing"

func TestSequenceAdmissionSelectorPinsAuthenticatedLineage(t *testing.T) {
	const selector = "fixture-reserved-route-01"
	const target = "shell:fixture"
	caller := &taskCaller{Subject: "owner", ClientID: "client", ConnectionID: "original-grant"}
	snapshot := &sequenceAdmissionSnapshot{byTarget: map[string]sequenceAdmissionRecord{target: {
		Selector: selector, Target: target, Machine: "physical-pin", Subject: caller.Subject, Client: caller.ClientID, Connection: caller.ConnectionID,
	}}}
	for _, tc := range []struct {
		name, id, target, machine string
		snapshot                  *sequenceAdmissionSnapshot
		caller                    *taskCaller
		want                      bool
	}{
		{"matching", selector, target, "physical-pin", snapshot, caller, true},
		{"persistence provider missing", selector, target, "physical-pin", nil, caller, false},
		{"same route replacement", selector, target, "another-pin", snapshot, caller, false},
		{"other route", selector, "shell:other", "physical-pin", snapshot, caller, false},
		{"stripped selector", "", target, "physical-pin", snapshot, caller, false},
		{"unknown identity", selector, target, "physical-pin", snapshot, nil, false},
		{"same client independent grant", selector, target, "physical-pin", snapshot, &taskCaller{Subject: "owner", ClientID: "client", ConnectionID: "sibling"}, false},
		{"compatibility route", "", target, "physical-pin", nil, caller, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.snapshot.matches(tc.id, tc.target, tc.machine, tc.caller); got != tc.want {
				t.Fatalf("allowed=%v expected=%v", got, tc.want)
			}
		})
	}
}
