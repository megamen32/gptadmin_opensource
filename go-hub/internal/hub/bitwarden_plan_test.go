package hub

import (
	"reflect"
	"sort"
	"testing"

	"github.com/megamen32/gptadmin/go-hub/internal/bitwarden"
)

var testKey = []byte("test-key")

func linked(ref, name, external, hash string) persistedSecretRequest {
	r := generatedRequest(ref, sharedVault, name, []string{"a.example"}, "acct", "ready", true)
	r.External, r.ExternalHash = external, hash
	return r
}

func ownedLink(ref, name, external, hash string) persistedSecretRequest {
	r := linked(ref, name, external, hash)
	r.OwnerFingerprint = "owner-a"
	return r
}

func TestLocalSecretsOfTakesOnlyLinkedCurrentValues(t *testing.T) {
	old := linked("r-old", "router.old", "bitwarden:1", "h0")
	old.ExternalOld = true
	requests := map[string]persistedSecretRequest{
		"r-cur":    linked("r-cur", "router", "bitwarden:1", "h1"),
		"r-old":    old,
		"r-plain":  generatedRequest("r-plain", sharedVault, "plain", nil, "", "ready", true),
		"r-own":    ownedLink("r-own", "mine", "bitwarden:2", "h2"),
		"r-nopair": linked("r-nopair", "gone", "bitwarden:3", "h3"),
	}
	values := map[string]string{"r-cur": "v1", "r-old": "v0", "r-plain": "p", "r-own": "x"}
	got := localSecretsOf(requests, values)
	want := map[string]bitwarden.LocalSecret{
		"bitwarden:1": {Value: "v1", Name: "router", Account: "acct", Scope: []string{"a.example"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("localSecretsOf = %+v, want %+v", got, want)
	}
}

func TestLastCopiedCarriesHashAndMissingCount(t *testing.T) {
	old := linked("r-old", "router.old", "bitwarden:1", "h0")
	old.ExternalOld = true
	requests := map[string]persistedSecretRequest{
		"r-cur":   linked("r-cur", "router", "bitwarden:1", "h1"),
		"r-old":   old,
		"r-two":   linked("r-two", "mail", "bitwarden:2", "h2"),
		"r-plain": generatedRequest("r-plain", sharedVault, "plain", nil, "", "ready", true),
	}
	got := lastCopied(requests, map[string]int{"bitwarden:2": 1})
	want := map[string]bitwarden.Copied{
		"bitwarden:1": {ValueHash: "h1"},
		"bitwarden:2": {ValueHash: "h2", MissingReads: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lastCopied = %+v, want %+v", got, want)
	}
}

func TestTakenNamesAreUnlinkedSharedSecrets(t *testing.T) {
	requests := map[string]persistedSecretRequest{
		"r-a": generatedRequest("r-a", sharedVault, "Mail", nil, "", "ready", true),
		"r-b": linked("r-b", "router", "bitwarden:1", "h"),
		"r-c": generatedRequest("r-c", "owner-a", "private", nil, "", "ready", true),
		"r-d": generatedRequest("r-d", sharedVault, "pending", nil, "", "pending", true),
		"r-e": generatedRequest("r-e", sharedVault, "plain-set", nil, "", "ready", false),
		"r-f": generatedRequest("r-f", sharedVault, "zeta", nil, "", "ready", true),
	}
	got := takenNames(requests)
	sort.Strings(got)
	want := []string{"Mail", "zeta"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("takenNames = %v, want %v", got, want)
	}
}

func TestAdoptionsLinkAnUnlinkedSecretWithTheSamePassword(t *testing.T) {
	requests := map[string]persistedSecretRequest{
		"r-same":  generatedRequest("r-same", sharedVault, "Router", nil, "", "ready", true),
		"r-diff":  generatedRequest("r-diff", sharedVault, "mail", nil, "", "ready", true),
		"r-owner": generatedRequest("r-owner", "owner-a", "vpn", nil, "", "ready", true),
	}
	values := map[string]string{"r-same": "pw-1", "r-diff": "old", "r-owner": "pw-3"}
	remote := []bitwarden.Secret{
		{External: "bitwarden:1", Name: "router", Value: "pw-1"},
		{External: "bitwarden:2", Name: "mail", Value: "pw-2"},
		{External: "bitwarden:3", Name: "vpn", Value: "pw-3"},
	}
	got := adoptions(testKey, requests, values, remote)
	if len(got) != 1 || got[0].Ref != "r-same" || got[0].External != "bitwarden:1" || got[0].Name != "Router" ||
		got[0].ValueHash != bitwarden.ValueHash(testKey, "pw-1") {
		t.Fatalf("adoptions = %+v", got)
	}
}

func TestAdoptionsSkipAmbiguousNames(t *testing.T) {
	requests := map[string]persistedSecretRequest{
		"r-1": generatedRequest("r-1", sharedVault, "router", nil, "", "ready", true),
	}
	remote := []bitwarden.Secret{
		{External: "bitwarden:1", Name: "router", Value: "pw"},
		{External: "bitwarden:2", Name: "Router", Value: "pw"},
	}
	if got := adoptions(testKey, requests, map[string]string{"r-1": "pw"}, remote); len(got) != 0 {
		t.Fatalf("ambiguous names were adopted: %+v", got)
	}
}

func TestAdoptionsSkipAnAlreadyLinkedItem(t *testing.T) {
	requests := map[string]persistedSecretRequest{
		"r-link": linked("r-link", "router", "bitwarden:1", "h"),
		"r-free": generatedRequest("r-free", sharedVault, "router-2", nil, "", "ready", true),
	}
	remote := []bitwarden.Secret{{External: "bitwarden:1", Name: "router", Value: "pw"}}
	values := map[string]string{"r-link": "pw", "r-free": "pw"}
	if got := adoptions(testKey, requests, values, remote); len(got) != 0 {
		t.Fatalf("linked item adopted again: %+v", got)
	}
}

func TestApplyAdoptionsLinksOnlyUnlinkedRecords(t *testing.T) {
	requests := map[string]persistedSecretRequest{
		"r-1": generatedRequest("r-1", sharedVault, "router", nil, "", "ready", true),
		"r-2": linked("r-2", "mail", "bitwarden:9", "h9"),
	}
	adopt := []adoption{
		{Ref: "r-1", External: "bitwarden:1", Name: "router", ValueHash: "h1"},
		{Ref: "r-2", External: "bitwarden:2", Name: "mail", ValueHash: "h2"},
		{Ref: "r-x", External: "bitwarden:3", Name: "x", ValueHash: "h3"},
	}
	out, n := applyAdoptions(requests, adopt)
	if n != 1 || out["r-1"].External != "bitwarden:1" || out["r-1"].ExternalHash != "h1" || out["r-2"].External != "bitwarden:9" {
		t.Fatalf("n=%d out=%+v", n, out)
	}
	if requests["r-1"].External != "" {
		t.Fatal("input was modified")
	}
}

func TestLocalValuesChangedComparesHashes(t *testing.T) {
	requests := map[string]persistedSecretRequest{
		"r-same": linked("r-same", "router", "bitwarden:1", bitwarden.ValueHash(testKey, "pw")),
		"r-new":  linked("r-new", "mail", "bitwarden:2", bitwarden.ValueHash(testKey, "old")),
	}
	if !localValuesChanged(testKey, requests, map[string]string{"r-same": "pw", "r-new": "typed"}) {
		t.Fatal("a changed local value was not seen")
	}
	if localValuesChanged(testKey, requests, map[string]string{"r-same": "pw", "r-new": "old"}) {
		t.Fatal("unchanged values reported as changed")
	}
}

func TestPlanRefsAndStillPlanned(t *testing.T) {
	old := linked("r-old", "router.old", "bitwarden:1", "h0")
	old.ExternalOld = true
	requests := map[string]persistedSecretRequest{
		"r-cur": linked("r-cur", "router", "bitwarden:1", "h1"),
		"r-old": old,
	}
	planned := planRefs(requests)
	if !reflect.DeepEqual(planned, map[string]string{"bitwarden:1": "r-cur"}) {
		t.Fatalf("planRefs = %v", planned)
	}
	actions := []bitwarden.Action{
		{Kind: bitwarden.ActionPushOut, External: "bitwarden:1"},
		{Kind: bitwarden.ActionCopyIn, External: "bitwarden:2"},
		{Kind: bitwarden.ActionForget, External: "bitwarden:3"},
	}
	fresh := map[string]persistedSecretRequest{
		"r-cur": linked("r-cur", "router", "bitwarden:1", "h1"),
		"r-new": linked("r-new", "mail", "bitwarden:2", "h2"),
	}
	// bitwarden:1 has another current record now, and bitwarden:2 got one after
	// the plan; both actions are dropped. bitwarden:3 is still without a record.
	before := map[string]persistedSecretRequest{"r-was": linked("r-was", "router", "bitwarden:1", "h1")}
	other := map[string]persistedSecretRequest{"r-was": linked("r-was", "router", "bitwarden:1", "h0")}
	failed := map[string]pushResult{"bitwarden:1": {Problem: pushFailedText}}
	confirmed := map[string]pushResult{"bitwarden:1": {Hash: "h2"}}
	for _, tc := range []struct {
		name    string
		planned map[string]persistedSecretRequest
		pushes  map[string]pushResult
		want    []string
	}{
		{"nothing was pushed", before, nil, []string{"bitwarden:3"}},
		{"the push failed", before, failed, []string{"bitwarden:3"}},
		{"the push is confirmed", before, confirmed, []string{"bitwarden:1", "bitwarden:3"}},
		{"the newer record agreed on another value", other, confirmed, []string{"bitwarden:3"}},
	} {
		var got []string
		for _, a := range stillPlanned(fresh, actions, tc.planned, tc.pushes) {
			got = append(got, a.External)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: kept %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNextMissingCountsOnce(t *testing.T) {
	missing := map[string]int{"bitwarden:9": 1}
	actions := []bitwarden.Action{
		{Kind: bitwarden.ActionMissing, External: "bitwarden:1"},
		{Kind: bitwarden.ActionForget, External: "bitwarden:9"},
		{Kind: bitwarden.ActionNothing, External: "bitwarden:2"},
		{Kind: bitwarden.ActionCopyIn, External: "bitwarden:3"},
	}
	got := nextMissing(missing, actions)
	if !reflect.DeepEqual(got, map[string]int{"bitwarden:1": 1}) {
		t.Fatalf("nextMissing = %v", got)
	}
	again := nextMissing(got, []bitwarden.Action{{Kind: bitwarden.ActionMissing, External: "bitwarden:1"}})
	if again["bitwarden:1"] != 1 {
		t.Fatalf("a missing item counted twice: %v", again)
	}
}
