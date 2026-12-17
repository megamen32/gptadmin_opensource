package lease_test

import (
	"testing"
	"time"

	"github.com/megamen32/gptadmin/bezhook/publisher/lease"
)

func TestClaim(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	existing := lease.Grant{Name: "app", Identity: "one", RunID: "run", Expires: now.Add(time.Hour)}
	for _, tc := range []struct {
		name, identity, run string
		ttl                 time.Duration
		grants              map[string]lease.Grant
		want                bool
	}{
		{"app", "one", "run", time.Hour, map[string]lease.Grant{"app": existing}, true},
		{"app", "one", "other", time.Hour, map[string]lease.Grant{"app": existing}, false},
		{"app", "two", "other", time.Hour, map[string]lease.Grant{"app": existing}, false},
		{"another", "one", "other", time.Hour, map[string]lease.Grant{"app": existing}, false},
		{"u-abc", "one", "run", time.Hour, nil, false},
		{"admin", "one", "run", time.Hour, nil, false},
		{"22-host-abc", "one", "run", time.Hour, nil, false},
		{"app", "one", "run", 0, nil, false},
		{"app", "one", "run", 73 * time.Hour, nil, false},
		{"app", "one", "run", time.Hour, nil, true},
	} {
		_, got := lease.Claim(tc.grants, tc.name, tc.identity, tc.run, tc.ttl, now, nil)
		if got != tc.want {
			t.Errorf("claim %q/%q/%q = %v", tc.name, tc.identity, tc.run, got)
		}
	}
}

func TestExistingClaimTimingAndReservations(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 500, time.UTC)
	g := lease.Grant{Name: "app", Identity: "one", RunID: "run", Expires: now.Add(time.Second)}
	got, ok := lease.Claim(map[string]lease.Grant{"app": g}, "app", "one", "run", time.Hour, now, nil)
	if !ok || !got.Expires.Equal(g.Expires) {
		t.Fatalf("replay extended expiry: %+v", got)
	}
	if lease.Active(g, "app", "one", "run", g.Expires) {
		t.Fatal("expired lease is active")
	}
	if _, ok := lease.Claim(map[string]lease.Grant{"app": g}, "app", "two", "run2", time.Hour, g.Expires, nil); !ok {
		t.Fatal("expired lease not reclaimable")
	}
	for _, name := range []string{"22-host-abc", "8080-node-abcdefghijkl"} {
		if lease.ValidName(name, nil) {
			t.Fatalf("node-shaped label %q was not reserved", name)
		}
	}
	if !lease.ValidName("1abc--abcdefghijkl", nil) {
		t.Fatal("reader namespace narrowed")
	}
}
