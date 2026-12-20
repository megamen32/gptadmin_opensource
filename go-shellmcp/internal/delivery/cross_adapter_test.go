package delivery

import "testing"

func TestSameOperationAcrossAdaptersAfterLostReply(t *testing.T) {
	op := Operation{Target: "owned-fixture", OperationID: "original-op", Payload: "exact encoded envelope"}
	stored := map[Operation]Receipt{}
	effects := 0
	execute := func(request Operation) Receipt {
		if out, ok := stored[request]; ok {
			return out
		}
		effects++
		out := Receipt{Target: request.Target, OperationID: request.OperationID, Encoded: "original receipt"}
		stored[request] = out
		return out
	}
	direct := Begin(op, true)
	original := execute(direct.Operation) // direct reached the fixture, result was lost.
	if got := AfterDirect(direct, Unknown, Receipt{}, SharingProof{}); got.Route != NoRoute {
		t.Fatal("unknown delivery without shared durable binding must not send")
	}
	next := AfterDirect(direct, Unknown, Receipt{}, SharingProof{Direct: op, Hub: op, SameDurableJournal: true})
	if next.Route != ExistingHub || next.Operation != direct.Operation {
		t.Fatal("Hub fallback changed route identity")
	}
	result := execute(next.Operation) // legacy adapter app boundary model, not an actual Hub.
	if result != original || effects != 1 {
		t.Fatalf("expected original receipt and one effect, got %#v/%d", result, effects)
	}
}
