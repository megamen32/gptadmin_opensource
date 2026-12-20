package delivery

import "testing"

func TestPrivateTerminalReadAfterUnknownRequiresSameTrustedBinding(t *testing.T) {
	op := Operation{"executor", "request", "opaque original"}
	q := Begin(op, true)
	binding := PrivateOwnerBinding{Operation: op, ExecutorID: "exec", ExecutorKeyFingerprint: "pin", JournalID: "journal", StableOwnerID: "owner", LeaseID: "lease", Verified: true}
	variants := []struct {
		name  string
		alter func(*PrivateOwnerBinding)
	}{
		{"wrong executor", func(b *PrivateOwnerBinding) { b.ExecutorID = "foreign" }},
		{"wrong key", func(b *PrivateOwnerBinding) { b.ExecutorKeyFingerprint = "foreign" }},
		{"wrong journal", func(b *PrivateOwnerBinding) { b.JournalID = "foreign" }},
		{"wrong owner", func(b *PrivateOwnerBinding) { b.StableOwnerID = "foreign" }},
		{"stale lease", func(b *PrivateOwnerBinding) { b.LeaseID = "old" }},
		{"unverified", func(b *PrivateOwnerBinding) { b.Verified = false }},
		{"wrong operation bytes", func(b *PrivateOwnerBinding) { b.Operation.Payload = "foreign" }},
	}
	for _, c := range variants {
		t.Run(c.name, func(t *testing.T) {
			mutated := binding
			c.alter(&mutated)
			if PlanPrivateTerminalLookup(true, q, Unknown, binding, mutated) != nil {
				t.Fatal("unbound read permitted")
			}
		})
	}
	empty := binding
	empty.JournalID = ""
	if PlanPrivateTerminalLookup(true, q, Unknown, empty, empty) != nil {
		t.Fatal("empty journal permitted")
	}
	if PlanPrivateTerminalLookup(false, q, Unknown, binding, binding) != nil {
		t.Fatal("private lookup silently enabled")
	}
	if PlanPrivateTerminalLookup(true, q, Received, binding, binding) != nil {
		t.Fatal("queried after terminal reply")
	}
	plan := PlanPrivateTerminalLookup(true, q, Unknown, binding, binding)
	if plan == nil {
		t.Fatal("verified exact owner read was not allowed")
	}
	target, id, owner, lease := plan.Scope()
	if target != op.Target || id != op.OperationID || owner != "owner" || lease != "lease" {
		t.Fatal("read scope changed")
	}
	good := PrivateTerminalAnswer{Binding: binding, Receipt: Receipt{op.Target, op.OperationID, "original receipt"}, Allowed: true, Terminal: true}
	if got := AcceptPrivateTerminalAnswer(plan, good); got == nil || *got != good.Receipt {
		t.Fatal("original terminal receipt changed")
	}
	for _, c := range variants {
		t.Run("answer "+c.name, func(t *testing.T) {
			changed := good
			c.alter(&changed.Binding)
			if AcceptPrivateTerminalAnswer(plan, changed) != nil {
				t.Fatal("accepted foreign or stale terminal answer")
			}
		})
	}
	for _, alter := range []func(*PrivateTerminalAnswer){
		func(a *PrivateTerminalAnswer) { a.Allowed = false },
		func(a *PrivateTerminalAnswer) { a.Terminal = false },
		func(a *PrivateTerminalAnswer) { a.Receipt.OperationID = "wrong-id" },
	} {
		changed := good
		alter(&changed)
		if AcceptPrivateTerminalAnswer(plan, changed) != nil {
			t.Fatal("accepted uncertain, forbidden, or mismatched terminal result")
		}
	}
}
