package delivery

import "testing"

func TestTransportCompatibility(t *testing.T) {
	op := Operation{"executor-A", "op-123", "exact-wire"}
	foreign := Operation{"executor-B", "op-123", "exact-wire"}
	newID := Operation{"executor-A", "new-op", "exact-wire"}
	newBytes := Operation{"executor-A", "op-123", "different"}
	fromHub := Begin(op, false)
	if fromHub.Route != ExistingHub || fromHub.Operation != op {
		t.Fatal("zero-config must retain Hub and original operation")
	}
	fromMesh := Begin(op, true)
	cases := []struct {
		name    string
		outcome Outcome
		receipt Receipt
		proof   SharingProof
		want    Decision
	}{
		{name: "pre-send fallback", outcome: NotSent, want: fromHub},
		{name: "unknown without proof", outcome: Unknown},
		{name: "same address not same journal", outcome: Unknown, proof: SharingProof{op, op, false}},
		{name: "verified same journal", outcome: Unknown, proof: SharingProof{op, op, true}, want: fromHub},
		{name: "never retarget", outcome: Unknown, proof: SharingProof{op, foreign, true}},
		{name: "never invent a new operation", outcome: Unknown, proof: SharingProof{op, newID, true}},
		{name: "never change encoded bytes", outcome: Unknown, proof: SharingProof{op, newBytes, true}},
		{name: "terminal exact original receipt", outcome: Received, receipt: Receipt{op.Target, op.OperationID, "original"}, want: Decision{Receipt: Receipt{op.Target, op.OperationID, "original"}}},
		{name: "foreign receipt never triggers fallback", outcome: Received, receipt: Receipt{foreign.Target, op.OperationID, "foreign"}},
		{name: "new-id receipt never triggers fallback", outcome: Received, receipt: Receipt{op.Target, newID.OperationID, "other"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AfterDirect(fromMesh, c.outcome, c.receipt, c.proof); got != c.want {
				t.Fatalf("got %#v, want %#v", got, c.want)
			}
		})
	}
	if got := AfterDirect(fromHub, NotSent, Receipt{}, SharingProof{}); got != (Decision{}) {
		t.Fatal("never fallback again after Hub")
	}
}
