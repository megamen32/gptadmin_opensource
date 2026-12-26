package bitwarden

import (
	"errors"
	"reflect"
	"testing"
)

var planKey = []byte("test-plan-key")

func hashOf(v string) string { return ValueHash(planKey, v) }

// one runs Plan for a single external key and returns its action.
func one(t *testing.T, last map[string]Copied, remote []Secret, local map[string]LocalSecret) Action {
	t.Helper()
	acts, err := Plan(planKey, last, remote, nil, local)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 {
		t.Fatalf("got %d actions, want 1: %+v", len(acts), acts)
	}
	return acts[0]
}

const ext = "bitwarden:item-1"

func remoteSecret(value, name string) Secret {
	return Secret{External: ext, Name: name, Scope: []string{"a.test"}, Account: "acc", Value: value}
}

func localSecret(value, name string) LocalSecret {
	return LocalSecret{Value: value, Name: name, Account: "acc", Scope: []string{"a.test"}}
}

// Each row of the table in the design, and the cases around it.
func TestPlanTable(t *testing.T) {
	tests := []struct {
		name   string
		last   map[string]Copied
		remote []Secret
		local  map[string]LocalSecret
		want   ActionKind
	}{
		{
			name:   "neither changed, same details: nothing",
			last:   map[string]Copied{ext: {ValueHash: hashOf("v1")}},
			remote: []Secret{remoteSecret("v1", "Mail")},
			local:  map[string]LocalSecret{ext: localSecret("v1", "Mail")},
			want:   ActionNothing,
		},
		{
			name:   "neither changed, name differs: update details",
			last:   map[string]Copied{ext: {ValueHash: hashOf("v1")}},
			remote: []Secret{remoteSecret("v1", "Mail")},
			local:  map[string]LocalSecret{ext: localSecret("v1", "Old")},
			want:   ActionUpdateDetails,
		},
		{
			name:   "neither changed, scope differs in order only: nothing",
			last:   map[string]Copied{ext: {ValueHash: hashOf("v1")}},
			remote: []Secret{{External: ext, Name: "Mail", Scope: []string{"b.test", "a.test"}, Value: "v1"}},
			local:  map[string]LocalSecret{ext: {Value: "v1", Name: "Mail", Scope: []string{"a.test", "b.test"}}},
			want:   ActionNothing,
		},
		{
			name:   "neither changed, local copy gone: nothing",
			last:   map[string]Copied{ext: {ValueHash: hashOf("v1")}},
			remote: []Secret{remoteSecret("v1", "Mail")},
			want:   ActionNothing,
		},
		{
			name:   "Bitwarden changed only: copy in",
			last:   map[string]Copied{ext: {ValueHash: hashOf("v1")}},
			remote: []Secret{remoteSecret("v2", "Mail")},
			local:  map[string]LocalSecret{ext: localSecret("v1", "Mail")},
			want:   ActionCopyIn,
		},
		{
			name:   "Bitwarden changed and local copy gone: copy in",
			last:   map[string]Copied{ext: {ValueHash: hashOf("v1")}},
			remote: []Secret{remoteSecret("v2", "Mail")},
			want:   ActionCopyIn,
		},
		{
			name:   "GPT Admin changed only (promote): push out",
			last:   map[string]Copied{ext: {ValueHash: hashOf("v1")}},
			remote: []Secret{remoteSecret("v1", "Mail")},
			local:  map[string]LocalSecret{ext: localSecret("v2", "Mail")},
			want:   ActionPushOut,
		},
		{
			name:   "both changed to the same value: record it",
			last:   map[string]Copied{ext: {ValueHash: hashOf("v1")}},
			remote: []Secret{remoteSecret("v3", "Mail")},
			local:  map[string]LocalSecret{ext: localSecret("v3", "Mail")},
			want:   ActionRecordSame,
		},
		{
			name:   "both changed to different values: conflict",
			last:   map[string]Copied{ext: {ValueHash: hashOf("v1")}},
			remote: []Secret{remoteSecret("v2", "Mail")},
			local:  map[string]LocalSecret{ext: localSecret("v3", "Mail")},
			want:   ActionConflict,
		},
		{
			name:   "new Bitwarden item, no local copy: copy in",
			remote: []Secret{remoteSecret("v1", "Mail")},
			want:   ActionCopyIn,
		},
		{
			name:   "new Bitwarden item, same value locally: record it",
			remote: []Secret{remoteSecret("v1", "Mail")},
			local:  map[string]LocalSecret{ext: localSecret("v1", "Mail")},
			want:   ActionRecordSame,
		},
		{
			name:   "new Bitwarden item, different value locally: conflict",
			remote: []Secret{remoteSecret("v1", "Mail")},
			local:  map[string]LocalSecret{ext: localSecret("v2", "Mail")},
			want:   ActionConflict,
		},
		{
			name:  "missing from Bitwarden, first read: missing",
			last:  map[string]Copied{ext: {ValueHash: hashOf("v1")}},
			local: map[string]LocalSecret{ext: localSecret("v1", "Mail")},
			want:  ActionMissing,
		},
		{
			name:  "missing from Bitwarden, second read in a row: forget",
			last:  map[string]Copied{ext: {ValueHash: hashOf("v1"), MissingReads: 1}},
			local: map[string]LocalSecret{ext: localSecret("v1", "Mail")},
			want:  ActionForget,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := one(t, tt.last, tt.remote, tt.local)
			if got.Kind != tt.want {
				t.Errorf("kind = %s, want %s (action %+v)", got.Kind, tt.want, got)
			}
		})
	}
}

func TestPlanCarriesValuesForTheApplyStep(t *testing.T) {
	r := remoteSecret("v2", "Mail")
	l := localSecret("v3", "Mail")
	conflict := one(t, map[string]Copied{ext: {ValueHash: hashOf("v1")}}, []Secret{r}, map[string]LocalSecret{ext: l})
	if conflict.Remote.Value != "v2" || conflict.Local.Value != "v3" {
		t.Errorf("conflict does not carry both values: %+v", conflict)
	}
	same := one(t, nil, []Secret{remoteSecret("v9", "Mail")}, map[string]LocalSecret{ext: localSecret("v9", "Mail")})
	if same.ValueHash != hashOf("v9") {
		t.Errorf("RecordSame hash = %q, want HMAC of the value", same.ValueHash)
	}
	if ValueHash(planKey, "v9") == ValueHash([]byte("other"), "v9") {
		t.Error("hash does not depend on the key")
	}
}

func TestPlanNeedsKeyAndSortsByExternal(t *testing.T) {
	if _, err := Plan(nil, nil, nil, nil, nil); !errors.Is(err, errPlanKey) {
		t.Errorf("empty key: err = %v", err)
	}
	empty, err := Plan(planKey, nil, nil, nil, nil)
	if err != nil || len(empty) != 0 {
		t.Errorf("nothing known: %v, %v", empty, err)
	}
	last := map[string]Copied{"bitwarden:b": {ValueHash: hashOf("x")}, "bitwarden:a": {ValueHash: hashOf("x")}}
	acts, err := Plan(planKey, last, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, a := range acts {
		order = append(order, a.External)
	}
	if !reflect.DeepEqual(order, []string{"bitwarden:a", "bitwarden:b"}) {
		t.Errorf("order = %v", order)
	}
}

// An item that is there but cannot be read is not a deleted item, however often that happens.
func TestPlanKeepsUnreadableItems(t *testing.T) {
	for _, missing := range []int{0, 1, 5} {
		last := map[string]Copied{ext: {ValueHash: hashOf("x"), MissingReads: missing}}
		acts, err := Plan(planKey, last, nil, []string{"item-1"}, map[string]LocalSecret{ext: localSecret("x", "Mail")})
		if err != nil || len(acts) != 1 || acts[0].Kind != ActionNothing {
			t.Errorf("missing reads %d: %+v, %v", missing, acts, err)
		}
	}
}
