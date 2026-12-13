//go:build virtualip

package blackbox_test

import (
	"maps"
	"net/netip"
	"strings"
	"testing"
)

type lease struct {
	product    string
	generation int
	prefix     netip.Prefix
}

// A false value retains ownership while the simulated interface is down.
type routes map[lease]bool
type operation int

const (
	start operation = iota
	heal
	stop
)

// No clock or external state: a caller supplies the observed generation and
// entire route snapshot. A failed decision leaves the input unchanged.
func reconcile(before routes, requested lease, op operation) (routes, bool) {
	_, owned := before[requested]
	switch op {
	case start:
		if owned {
			return before, false
		}
	case heal, stop:
		if !owned {
			return before, false
		}
	default:
		return before, false
	}
	if op != stop {
		for existing := range before {
			if existing != requested && existing.prefix.Overlaps(requested.prefix) {
				return before, false
			}
		}
	}
	after := make(routes, len(before)+1)
	maps.Copy(after, before)
	if op == stop {
		delete(after, requested)
	} else {
		after[requested] = true
	}
	return after, true
}

// These are independent synthetic owners, not integrations with installed products.
func TestVirtualRouteOwnership(t *testing.T) {
	mesh := lease{"mesh", 1, netip.MustParsePrefix("203.0.113.10/24")}
	cli := lease{"cli", 1, netip.MustParsePrefix("203.0.113.10/24")}
	other := lease{"other", 8, netip.MustParsePrefix("203.0.113.10/24")}
	for _, owner := range []lease{mesh, cli} {
		t.Run(owner.product, func(t *testing.T) {
			neighbor := mesh
			if owner == mesh {
				neighbor = cli
			}
			alone, ok := reconcile(nil, owner, start)
			if !ok || !maps.Equal(alone, routes{owner: true}) {
				t.Fatal("standalone start failed")
			}
			base := routes{neighbor: true, other: true}
			live, ok := reconcile(base, owner, start)
			if !ok || !maps.Equal(live, routes{owner: true, neighbor: true, other: true}) {
				t.Fatal("coexistence failed")
			}
			broken := routes{owner: false, neighbor: true, other: true}
			healed, ok := reconcile(broken, owner, heal)
			if !ok || !maps.Equal(healed, live) || broken[owner] {
				t.Fatal("heal did not repair just the owned route")
			}
			stopped, ok := reconcile(healed, owner, stop)
			if !ok || !maps.Equal(stopped, base) || !maps.Equal(healed, live) {
				t.Fatal("stop changed unrelated routes")
			}
			for _, invalid := range []lease{
				{owner.product, owner.generation + 1, owner.prefix},
				{neighbor.product, owner.generation, owner.prefix},
			} {
				for _, op := range []operation{stop, heal} {
					got, ok := reconcile(maps.Clone(broken), invalid, op)
					if ok || !maps.Equal(got, broken) {
						t.Fatal("stale or foreign ownership accepted")
					}
				}
			}
			for _, prefix := range []netip.Prefix{neighbor.prefix, netip.PrefixFrom(neighbor.prefix.Addr(), 25), netip.MustParsePrefix("203.0.113.10/14")} {
				conflict := owner
				conflict.prefix = prefix
				got, ok := reconcile(maps.Clone(base), conflict, start)
				if ok || !maps.Equal(got, base) {
					t.Fatalf("accepted overlap %v", prefix)
				}
				drift := routes{neighbor: true, conflict: false, other: true}
				got, ok = reconcile(maps.Clone(drift), conflict, heal)
				if ok || !maps.Equal(got, drift) {
					t.Fatalf("heal accepted overlap %v", prefix)
				}
			}
		})
	}
}

// Only canonical synthetic split-DNS zones are modeled. No resolver is called.
type dnsLease struct {
	product    string
	generation int
	zone       string
}

type dnsState map[dnsLease]string

func updateDNS(before dnsState, requested dnsLease, expected, next string) (dnsState, bool) {
	current, exists := before[requested]
	if current != expected || (!exists && next == "") {
		return before, false
	}
	for other := range before {
		if other == requested {
			continue
		}
		a, b := "."+other.zone, "."+requested.zone
		if strings.HasSuffix(a, b) || strings.HasSuffix(b, a) {
			return before, false
		}
	}
	after := make(dnsState, len(before)+1)
	maps.Copy(after, before)
	if next == "" {
		delete(after, requested)
	} else {
		after[requested] = next
	}
	return after, true
}

func TestVirtualDNSOwnership(t *testing.T) {
	for _, owner := range []string{"mesh", "cli"} {
		t.Run(owner, func(t *testing.T) {
			neighbor := "mesh"
			if owner == neighbor {
				neighbor = "cli"
			}
			mine := dnsLease{owner, 1, owner + ".test"}
			theirs := dnsLease{neighbor, 2, neighbor + ".test"}
			base := dnsState{theirs: "192.0.2.2"}
			want := dnsState{theirs: "192.0.2.2", mine: "192.0.2.1"}
			live, ok := updateDNS(maps.Clone(base), mine, "", "192.0.2.1")
			if !ok || !maps.Equal(live, want) {
				t.Fatal("DNS start replaced neighbor")
			}
			broken := dnsState{mine: "", theirs: "192.0.2.2"}
			healed, ok := updateDNS(broken, mine, "", "192.0.2.1")
			if !ok || !maps.Equal(healed, want) || broken[mine] != "" {
				t.Fatal("DNS heal changed neighbor or input")
			}
			stopped, ok := updateDNS(healed, mine, "192.0.2.1", "")
			if !ok || !maps.Equal(stopped, base) || !maps.Equal(healed, want) {
				t.Fatal("DNS stop changed neighbor")
			}
			for _, conflict := range []dnsLease{{owner, 1, theirs.zone}, {owner, 1, "sub." + theirs.zone}, {owner, 1, "test"}, {owner, 2, mine.zone}} {
				got, ok := updateDNS(maps.Clone(want), conflict, "", "192.0.2.3")
				if ok || !maps.Equal(got, want) {
					t.Fatal("DNS conflict overwrote existing state")
				}
			}
			got, ok := updateDNS(maps.Clone(want), mine, "192.0.2.99", "")
			if ok || !maps.Equal(got, want) {
				t.Fatal("rollback ignored changed DNS readback")
			}
		})
	}
}
