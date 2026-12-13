package main

import "testing"

func TestObserverIdentity(t *testing.T) {
	if !observerMatches("a", "a", "b", "a") || observerMatches("b", "a", "b", "a") || observerMatches("c", "a", "b", "c") {
		t.Fatal("observer must be the exact enrolled local peer")
	}
}

func TestAdmission(t *testing.T) {
	a := observation{ID: "a", Writer: "a", Role: "writer", Revision: "old", Roster: "pair", Fresh: true, Writable: true, Idle: true}
	b := observation{ID: "b", Writer: "a", Role: "reader", Revision: "stable", Roster: "pair", Fresh: true, Idle: true}
	if !admit(a, b, "a", "b", "old", "stable") {
		t.Fatal("healthy pair rejected")
	}
	for name, change := range map[string]func(*observation){
		"hold": func(x *observation) { x.Held = true }, "busy": func(x *observation) { x.Idle = false },
		"roster": func(x *observation) { x.Roster = "different" }, "stale": func(x *observation) { x.Fresh = false },
		"split": func(x *observation) { x.Writable = true }, "drift": func(x *observation) { x.Revision = "unexpected" },
		"identity": func(x *observation) { x.ID = "other" }, "election": func(x *observation) { x.Writer = "b" },
	} {
		bad := b
		change(&bad)
		if admit(a, bad, "a", "b", "old", "stable") {
			t.Error(name)
		}
	}
	a.Held = true
	if admit(a, b, "a", "b", "old", "stable") {
		t.Fatal("writer hold ignored")
	}
}
