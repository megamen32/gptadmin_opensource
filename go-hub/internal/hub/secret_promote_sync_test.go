package hub

import "testing"

// Table rows for promote of a secret synced from Bitwarden. The owner's
// NAME.new takes the place of a shared synced NAME.

func syncedRequest(ref, name, external string) persistedSecretRequest {
	r := generatedRequest(ref, sharedVault, name, []string{"login.example"}, "agent-user", "ready", true)
	r.External, r.ExternalHash, r.Label = external, "hash-"+ref, "Login "+name
	return r
}

func TestPlanPromoteSyncedSecret(t *testing.T) {
	const owner = "owner-a"
	const ext = "bitwarden:item-1"
	allShared := func(persistedSecretRequest) bool { return true }
	base := func(extra ...persistedSecretRequest) map[string]persistedSecretRequest {
		out := map[string]persistedSecretRequest{
			"s-cur": syncedRequest("s-cur", "router", ext),
			"r-new": generatedRequest("r-new", owner, "router.new", nil, "", "ready", true),
		}
		for _, r := range extra {
			out[r.Ref] = r
		}
		return out
	}

	t.Run("the new value takes NAME and the old one becomes NAME.old", func(t *testing.T) {
		requests := base()
		plan := planPromote(requests, allShared, owner, "router")
		if plan.Refusal != "" || !plan.Synced {
			t.Fatalf("refused or not marked synced: %+v", plan)
		}
		next := plan.Requests["r-new"]
		if next.OwnerFingerprint != sharedVault || next.Name != "router" || next.External != ext || next.ExternalHash != "hash-s-cur" {
			t.Fatalf("new current = %+v", next)
		}
		if next.Label != "Login router" || len(next.Scope) != 1 || next.Scope[0] != "login.example" || next.Account != "agent-user" {
			t.Fatalf("details not taken from the old current: %+v", next)
		}
		old := plan.Requests["s-cur"]
		if old.Name != "router.old" || !old.ExternalOld || old.OwnerFingerprint != sharedVault || old.External != ext {
			t.Fatalf("old current = %+v", old)
		}
		if len(plan.Requests) != 2 {
			t.Fatalf("entries = %d, want 2", len(plan.Requests))
		}
	})

	t.Run("an earlier shared NAME.old of the same item is removed", func(t *testing.T) {
		prev := syncedRequest("s-prev", "router.old", ext)
		prev.ExternalOld = true
		plan := planPromote(base(prev), allShared, owner, "router")
		if plan.Refusal != "" {
			t.Fatalf("refused: %s", plan.Refusal)
		}
		if _, kept := plan.Requests["s-prev"]; kept || plan.Previous != "s-prev" {
			t.Fatalf("earlier NAME.old kept: previous %q", plan.Previous)
		}
	})

	t.Run("a NAME.old of another item stays", func(t *testing.T) {
		other := syncedRequest("s-other", "router.old", "bitwarden:item-9")
		other.ExternalOld = true
		plan := planPromote(base(other), allShared, owner, "router")
		if _, kept := plan.Requests["s-other"]; !kept || plan.Previous != "" {
			t.Fatalf("another item's NAME.old was touched: previous %q", plan.Previous)
		}
	})

	t.Run("the caller's own NAME.old is left alone", func(t *testing.T) {
		own := generatedRequest("r-own-old", owner, "router.old", nil, "", "ready", true)
		plan := planPromote(base(own), allShared, owner, "router")
		if plan.Refusal != "" {
			t.Fatalf("refused: %s", plan.Refusal)
		}
		if _, kept := plan.Requests["r-own-old"]; !kept {
			t.Fatal("the caller's own NAME.old was removed")
		}
	})

	refusals := []struct {
		name    string
		req     map[string]persistedSecretRequest
		visible func(persistedSecretRequest) bool
	}{
		{"no NAME.new", map[string]persistedSecretRequest{"s-cur": syncedRequest("s-cur", "router", ext)}, allShared},
		{"the synced secret is not visible to the caller", base(), func(r persistedSecretRequest) bool { return r.OwnerFingerprint == owner }},
		{"a shared secret without a link", map[string]persistedSecretRequest{
			"s-cur": generatedRequest("s-cur", sharedVault, "router", nil, "", "ready", true),
			"r-new": generatedRequest("r-new", owner, "router.new", nil, "", "ready", true)}, allShared},
	}
	for _, tc := range refusals {
		t.Run("refuses when "+tc.name, func(t *testing.T) {
			plan := planPromote(tc.req, tc.visible, owner, "router")
			if plan.Refusal == "" || plan.Requests != nil || plan.Synced {
				t.Fatalf("expected refusal, got %+v", plan)
			}
		})
	}
}
