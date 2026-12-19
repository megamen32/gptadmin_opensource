package hub

import (
	"testing"
	"time"
)

func TestDrainingReceiptRouteIsExactAndIdentityPinned(t *testing.T) {
	now := time.Unix(1000, 0)
	member := nodeMember{NodeID: "node-b", Name: "shell:b", State: nodeStateDraining,
		LocalID: "executor-b", LocalFingerprint: "pinned", LeaseExpires: now.Add(time.Second),
		OutboundWS: true, Capabilities: []string{"executor"}, Endpoints: []string{"https://b.example"}}
	id, err := encodeOwnerHandle("task", member.NodeID, "task-one")
	if err != nil {
		t.Fatal(err)
	}
	read := ownerRead{Action: "task", ID: id, Hint: ownerHint{OwnerID: member.NodeID}}
	if peer, ok := drainingReceiptPeer(&member, read, now); !ok || peer.target != member.Name {
		t.Fatalf("expected exact enrolled receipt route; got %v, %v", peer, ok)
	}
	for _, test := range []struct {
		name   string
		change func(*ownerRead, *nodeMember)
	}{
		{"not task", func(r *ownerRead, m *nodeMember) { r.Action = "job" }},
		{"unscoped", func(r *ownerRead, m *nodeMember) { r.ID = "task-one" }},
		{"mismatched owner", func(r *ownerRead, m *nodeMember) { r.Hint.OwnerID = "node-x" }},
		{"mismatched target", func(r *ownerRead, m *nodeMember) { r.Hint.OwnerTarget = "shell:x" }},
		{"mismatched endpoint", func(r *ownerRead, m *nodeMember) { r.Hint.OwnerEndpoint = "https://x.example" }},
		{"no lease", func(r *ownerRead, m *nodeMember) { m.LeaseExpires = now }},
		{"no auth pin", func(r *ownerRead, m *nodeMember) { m.LocalFingerprint = "" }},
		{"no websocket", func(r *ownerRead, m *nodeMember) { m.OutboundWS = false }},
		{"mutating", func(r *ownerRead, m *nodeMember) { r.Action = "cancel" }},
		{"replica", func(r *ownerRead, m *nodeMember) { r.Replica = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, m := read, member
			test.change(&r, &m)
			if _, ok := drainingReceiptPeer(&m, r, now); ok {
				t.Fatal("unapproved draining route")
			}
		})
	}
}
