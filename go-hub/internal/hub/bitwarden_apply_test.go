package hub

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/megamen32/gptadmin/go-hub/internal/bitwarden"
)

// freshIDs returns ids "n1", "n2", ... so that the table can name them.
func freshIDs() func() string {
	n := 0
	return func() string {
		n++
		return fmt.Sprintf("n%d", n)
	}
}

func applyInputForTest() applyInput {
	return applyInput{Key: testKey, Now: 500, Fresh: freshIDs(), Pushed: map[string]pushResult{}}
}

func TestApplyCopyInReplacesTheCurrentAndKeepsOldAsNameOld(t *testing.T) {
	requests := map[string]persistedSecretRequest{
		"r-cur": linked("r-cur", "router", "bitwarden:1", "h-old"),
	}
	actions := []bitwarden.Action{{Kind: bitwarden.ActionCopyIn, External: "bitwarden:1",
		Remote: bitwarden.Secret{External: "bitwarden:1", Name: "router", Account: "u2", Scope: []string{"b.example"}, Value: "pw-new"}}}
	res := applyPlan(requests, actions, applyInputForTest())
	prev := res.Requests["r-cur"]
	if prev.Name != "router.old" || !prev.ExternalOld || prev.External != "bitwarden:1" {
		t.Fatalf("previous = %+v", prev)
	}
	cur := res.Requests["n1"]
	if cur.Name != "router" || cur.OwnerFingerprint != sharedVault || cur.External != "bitwarden:1" || cur.ExternalHash != bitwarden.ValueHash(testKey, "pw-new") ||
		cur.Account != "u2" || cur.Label != "router" || cur.EnvName != "GPTADMIN_SECRET" || !cur.Remember || cur.Status != "ready" || cur.ExpiresAt != rememberedSecretExpiry {
		t.Fatalf("current = %+v", cur)
	}
	if !reflect.DeepEqual(res.Writes, []secretWrite{{Ref: "n1", Value: "pw-new"}}) {
		t.Fatalf("writes = %+v", res.Writes)
	}
	if res.Counts["copy_in"] != 1 {
		t.Fatalf("counts = %v", res.Counts)
	}
}

func TestApplyCopyInRemovesEarlierNameOldOfTheSameItem(t *testing.T) {
	old := linked("r-prev", "router.old", "bitwarden:1", "h0")
	old.ExternalOld = true
	other := linked("r-other", "mail.old", "bitwarden:2", "h9")
	other.ExternalOld = true
	requests := map[string]persistedSecretRequest{
		"r-cur":   linked("r-cur", "router", "bitwarden:1", "h1"),
		"r-prev":  old,
		"r-other": other,
	}
	actions := []bitwarden.Action{{Kind: bitwarden.ActionCopyIn, External: "bitwarden:1",
		Remote: bitwarden.Secret{External: "bitwarden:1", Name: "router", Value: "pw"}}}
	res := applyPlan(requests, actions, applyInputForTest())
	if _, kept := res.Requests["r-prev"]; kept {
		t.Fatal("earlier NAME.old of the item stayed")
	}
	if _, kept := res.Requests["r-other"]; !kept {
		t.Fatal("NAME.old of another item was removed")
	}
}

func TestApplyCopyInWithoutLocalCopyCreatesOne(t *testing.T) {
	res := applyPlan(map[string]persistedSecretRequest{}, []bitwarden.Action{{Kind: bitwarden.ActionCopyIn, External: "bitwarden:7",
		Remote: bitwarden.Secret{External: "bitwarden:7", Name: "vpn", Account: "me", Scope: []string{"vpn.example"}, Value: "pw"}}}, applyInputForTest())
	got := res.Requests["n1"]
	if got.Name != "vpn" || got.Label != "vpn" || got.External != "bitwarden:7" || got.OwnerFingerprint != sharedVault || got.TokenHash == "" || got.Ref != "n1" {
		t.Fatalf("created = %+v", got)
	}
	if len(res.Requests) != 1 || len(res.Writes) != 1 {
		t.Fatalf("requests %d writes %d", len(res.Requests), len(res.Writes))
	}
}

func TestApplyTable(t *testing.T) {
	base := func() map[string]persistedSecretRequest {
		return map[string]persistedSecretRequest{"r-cur": linked("r-cur", "router", "bitwarden:1", "h1")}
	}
	cases := []struct {
		name    string
		action  bitwarden.Action
		check   func(t *testing.T, out map[string]persistedSecretRequest)
		counted string
	}{
		{
			name:   "update details takes name, account and scope",
			action: bitwarden.Action{Kind: bitwarden.ActionUpdateDetails, External: "bitwarden:1", Remote: bitwarden.Secret{Name: "router2", Account: "z", Scope: []string{"z.example"}}},
			check: func(t *testing.T, out map[string]persistedSecretRequest) {
				r := out["r-cur"]
				if r.Name != "router2" || r.Account != "z" || len(r.Scope) != 1 || r.Scope[0] != "z.example" || r.ExternalHash != "h1" {
					t.Fatalf("got %+v", r)
				}
			},
			counted: "update_details",
		},
		{
			name:   "record same stores the hash and clears the problem",
			action: bitwarden.Action{Kind: bitwarden.ActionRecordSame, External: "bitwarden:1", ValueHash: "h2"},
			check: func(t *testing.T, out map[string]persistedSecretRequest) {
				if r := out["r-cur"]; r.ExternalHash != "h2" || r.SyncProblem != "" {
					t.Fatalf("got %+v", r)
				}
			},
			counted: "record_same",
		},
		{
			name:   "conflict sets only the problem",
			action: bitwarden.Action{Kind: bitwarden.ActionConflict, External: "bitwarden:1"},
			check: func(t *testing.T, out map[string]persistedSecretRequest) {
				r := out["r-cur"]
				if r.SyncProblem != conflictText || r.ExternalHash != "h1" || r.Name != "router" {
					t.Fatalf("got %+v", r)
				}
			},
			counted: "conflict",
		},
		{
			name:   "forget removes the record and its NAME.old",
			action: bitwarden.Action{Kind: bitwarden.ActionForget, External: "bitwarden:1"},
			check: func(t *testing.T, out map[string]persistedSecretRequest) {
				if len(out) != 0 {
					t.Fatalf("records left: %+v", out)
				}
			},
			counted: "forget",
		},
		{
			name:   "nothing changes the store",
			action: bitwarden.Action{Kind: bitwarden.ActionNothing, External: "bitwarden:1"},
			check: func(t *testing.T, out map[string]persistedSecretRequest) {
				if !reflect.DeepEqual(out, base()) {
					t.Fatalf("changed: %+v", out)
				}
			},
		},
		{
			name:   "missing is not a change to the store",
			action: bitwarden.Action{Kind: bitwarden.ActionMissing, External: "bitwarden:1"},
			check: func(t *testing.T, out map[string]persistedSecretRequest) {
				if !reflect.DeepEqual(out, base()) {
					t.Fatalf("changed: %+v", out)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := applyPlan(base(), []bitwarden.Action{tc.action}, applyInputForTest())
			tc.check(t, res.Requests)
			if tc.counted != "" && res.Counts[tc.counted] != 1 {
				t.Fatalf("counts = %v, want %s", res.Counts, tc.counted)
			}
		})
	}
}

func TestApplyPushOutUsesTheResult(t *testing.T) {
	requests := map[string]persistedSecretRequest{"r-cur": linked("r-cur", "router", "bitwarden:1", "h1")}
	action := []bitwarden.Action{{Kind: bitwarden.ActionPushOut, External: "bitwarden:1"}}

	in := applyInputForTest()
	in.Pushed["bitwarden:1"] = pushResult{Hash: "h2"}
	if res := applyPlan(requests, action, in); res.Requests["r-cur"].ExternalHash != "h2" || res.Requests["r-cur"].SyncProblem != "" {
		t.Fatalf("success: %+v", res.Requests["r-cur"])
	}

	in = applyInputForTest()
	in.Pushed["bitwarden:1"] = pushResult{Problem: pushFailedText}
	res := applyPlan(requests, action, in)
	if res.Requests["r-cur"].ExternalHash != "h1" || res.Requests["r-cur"].SyncProblem != pushFailedText {
		t.Fatalf("failure: %+v", res.Requests["r-cur"])
	}

	res = applyPlan(requests, action, applyInputForTest())
	if !reflect.DeepEqual(res.Requests, requests) {
		t.Fatal("a push without a result changed the store")
	}
}

func TestApplyDoesNotTouchInputAndSkipsUnknownItems(t *testing.T) {
	requests := map[string]persistedSecretRequest{"r-cur": linked("r-cur", "router", "bitwarden:1", "h1")}
	res := applyPlan(requests, []bitwarden.Action{{Kind: bitwarden.ActionConflict, External: "bitwarden:404"}}, applyInputForTest())
	if !reflect.DeepEqual(res.Requests, requests) || len(res.Counts) != 0 {
		t.Fatalf("unknown item changed the store: %+v %v", res.Requests, res.Counts)
	}
	if requests["r-cur"].SyncProblem != "" {
		t.Fatal("input was modified")
	}
}
