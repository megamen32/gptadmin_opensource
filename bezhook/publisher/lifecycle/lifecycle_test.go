package lifecycle

import (
	"testing"
	"time"
)

func TestClaimDecisions(t *testing.T) {
	now := time.Unix(100, 50)
	existing := Grant{Name: "app", Owner: "alice", Run: "run", Expires: now.Add(time.Second)}
	for _, tc := range []struct {
		name                    string
		old                     Grant
		candidate               Grant
		present, rejectExisting bool
		want                    ClaimDecision
	}{
		{"new", Grant{}, existing, false, false, New},
		{"reader replay", existing, existing, true, false, Replay},
		{"server collision even for same holder", existing, existing, true, true, Conflict},
		{"other run", existing, Grant{Name: "app", Owner: "alice", Run: "other"}, true, false, Conflict},
		{"other holder", existing, Grant{Name: "app", Owner: "bob", Run: "other"}, true, false, Conflict},
		{"same holder other name", existing, Grant{Name: "other", Owner: "alice", Run: "other"}, true, false, Conflict},
		{"other holder other name", existing, Grant{Name: "other", Owner: "bob", Run: "other"}, true, false, New},
		{"expired reader", Grant{Name: "app", Owner: "alice", Expires: now}, existing, true, false, New},
		{"expired server", Grant{Expires: now}, existing, true, true, Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Claim(tc.old, tc.candidate, tc.present, now, tc.rejectExisting); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	if Matches(existing, Grant{Name: "app", Owner: "alice", Run: "run"}, existing.Expires, true) {
		t.Fatal("expired holder matched")
	}
	if !Matches(existing, Grant{Name: "app", Owner: "alice", Run: "run"}, existing.Expires, false) {
		t.Fatal("expired owner could not release")
	}
}

func TestServerLabelClassification(t *testing.T) {
	for _, tc := range []struct {
		label          string
		reserved, host bool
	}{
		{"22-host-abc", true, false},
		{"8080-node-abcdefghijkl", true, true},
		{"1abc--abcdefghijkl", false, false},
		{"reader", false, false},
	} {
		_, ok := ServerLabelID(tc.label)
		if got := ReservedServerLabel(tc.label); got != tc.reserved || ok != tc.host {
			t.Errorf("%q reserved=%v host=%v", tc.label, got, ok)
		}
	}
}
