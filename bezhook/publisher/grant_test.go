package publisher

import "testing"

func TestGrantDecisions(t *testing.T) {
	state := State{Grants: map[string]Grant{"one": {ID: "one", Owner: "alice", Expires: 100}}}
	for _, tc := range []struct {
		name string
		got  bool
		want bool
	}{
		{"owner before expiry", Visible(state.Grants["one"], "alice", 99), true},
		{"non-owner denied", Visible(state.Grants["one"], "bob", 99), false},
		{"expiry denied", Visible(state.Grants["one"], "alice", 100), false},
		{"revoked denied", Visible(Grant{Owner: "alice", Expires: 100, Revoked: true}, "alice", 99), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Fatalf("got %v, want %v", tc.got, tc.want)
			}
		})
	}
	updated, ok := Insert(state, Grant{ID: "one", Owner: "bob"}, "changed.test", 99)
	if ok || updated.Grants["one"].Owner != "alice" || updated.BaseDomain != "" {
		t.Fatalf("collision changed existing state: %+v", updated)
	}
	updated, ok = Revoke(state, "one", "bob")
	if ok || updated.Grants["one"].Revoked {
		t.Fatal("non-owner revoked grant")
	}
	updated, ok = Revoke(state, "one", "alice")
	if !ok || !updated.Grants["one"].Revoked || state.Grants["one"].Revoked {
		t.Fatal("owner revocation must not mutate input")
	}
	updated, ok = Insert(state, Grant{ID: "two", Owner: "alice", Expires: 100}, "new.test", 99)
	if !ok || updated.BaseDomain != "new.test" || len(updated.Grants) != 2 || len(state.Grants) != 1 {
		t.Fatal("insert must preserve input and update domain with the grant")
	}
}

func TestExistingExpiredGrantContracts(t *testing.T) {
	state := State{Grants: map[string]Grant{"one": {ID: "one", Owner: "alice", Expires: 100}}}
	if Visible(state.Grants["one"], "alice", 100) {
		t.Fatal("expired grant listed")
	}
	if _, ok := Insert(state, Grant{ID: "one", Owner: "alice"}, "", 1000); ok {
		t.Fatal("expired identifier overwritten")
	}
	revoked, ok := Revoke(state, "one", "alice")
	if !ok || !revoked.Grants["one"].Revoked {
		t.Fatal("owner cannot revoke expired grant")
	}
	if _, ok := Revoke(revoked, "one", "alice"); !ok {
		t.Fatal("revocation must remain idempotent")
	}
}
