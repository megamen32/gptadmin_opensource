package hub

import "testing"

func TestOrderedIngressAgreement(t *testing.T) {
	a := orderedObservation{Node: "a", Writer: "b", Generation: 7}
	b := orderedObservation{Node: "b", Writer: "b", Generation: 7, Writable: true}
	if agreedWriter(a, b) != "b" || agreedWriter(b, a) != "b" {
		t.Fatal("reader first or writer first must select b")
	}
	for _, bad := range []orderedObservation{{}, a, {Node: "b", Writer: "a", Generation: 7, Writable: true}, {Node: "b", Writer: "b", Generation: 6, Writable: true}, {Node: "b", Writer: "b", Generation: 7}} {
		if agreedWriter(a, bad) != "" {
			t.Fatal("unsafe writer admitted", bad)
		}
	}
	a.Digest = "different"
	if agreedWriter(a, b) != "" {
		t.Fatal("divergent snapshots at equal generation admitted")
	}
	a.Digest = b.Digest
	a.Writable = true
	if agreedWriter(a, b) != "" {
		t.Fatal("two writers admitted")
	}
}
