package delivery

import (
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

func TestExistingHubRouteDoesNotProveDirectJournalBinding(t *testing.T) {
	// Existing direct and authenticated Hub fixtures use different identity
	// derivations; public metadata does not attest cross-adapter journal ownership.
	payload := "same encoded envelope"
	direct := Operation{Target: "shell:fixture", OperationID: strings.Repeat("a", 64), Payload: payload}
	hub := Operation{Target: direct.Target, OperationID: (operationwire.Envelope{
		Stream: strings.Repeat("b", 64), Sequence: 1, Request: strings.Repeat("c", 64),
	}).String(), Payload: payload}
	plan := Begin(direct, true)
	sends := 0
	for _, proof := range []SharingProof{
		{Direct: direct, Hub: hub, SameDurableJournal: true},
		{Direct: direct, Hub: direct, SameDurableJournal: false},
	} {
		if next := AfterDirect(plan, Unknown, Receipt{}, proof); next.Route != NoRoute {
			sends++
		}
	}
	if sends != 0 {
		t.Fatalf("unproven admitted call must not enter existing Hub route; sent %d", sends)
	}
}
