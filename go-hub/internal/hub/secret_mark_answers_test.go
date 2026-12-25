package hub

import (
	"reflect"
	"testing"
	"time"
)

// Table test for the mark text an answer gives for one secret (finding 6).
func TestSecretMarkFor(t *testing.T) {
	const ref = "vFyMQenRtxvCyGoKJPPbmT7O"
	cases := []struct {
		name    string
		secret  string
		visible []string
		want    string
	}{
		{"unique name", "router", []string{"router", "switch"}, "<secret:router>"},
		{"name is matched case-insensitively", "Router", []string{"router", "switch"}, "<secret:Router>"},
		{"ambiguous name falls back to ref", "router", []string{"router", "ROUTER"}, "<secret:" + ref + ">"},
		{"no name falls back to ref", "", []string{"switch"}, "<secret:" + ref + ">"},
		{"hidden is never a label", "hidden", []string{"hidden"}, "<secret:" + ref + ">"},
		{"name outside the label pattern falls back to ref", "my key", []string{"my key"}, "<secret:" + ref + ">"},
		{"dotted replacement name is a label", "router.new", []string{"router", "router.new"}, "<secret:router.new>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := secretMarkFor(ref, tc.secret, tc.visible); got != tc.want {
				t.Fatalf("secretMarkFor = %q, want %q", got, tc.want)
			}
		})
	}
}

// The metadata of a secret gains only the mark; the secret's own fields are unchanged.
func TestMetaWithMarkAddsOnlyTheMark(t *testing.T) {
	meta := SecretMeta{Ref: "r1", Name: "router", Label: "Router", Scope: []string{"router.example"}, Account: "admin",
		Status: "ready", CreatedAt: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)}
	got := metaWithMark(meta, "<secret:router>")
	want := map[string]any{"secret_ref": "r1", "name": "router", "label": "Router", "scope": []any{"router.example"},
		"account": "admin", "status": "ready", "created_at": "2026-12-25T00:00:00Z", "mark": "<secret:router>"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("metaWithMark = %#v, want %#v", got, want)
	}
}
