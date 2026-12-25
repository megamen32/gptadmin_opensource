package hub

import (
	"reflect"
	"testing"
)

// Table test for the pure choice of a generated secret's fields (B2): what the
// caller gave wins; what the caller did not give comes from the current secret.
func TestGenerateFieldsFor(t *testing.T) {
	current := &persistedSecretRequest{Name: "router-admin", Label: "Router", EnvName: "ROUTER_SECRET",
		Account: "admin", Scope: []string{"router.example"}}
	bare := &persistedSecretRequest{Name: "router-admin", Scope: []string{"router.example"}}
	cases := []struct {
		name      string
		requested generateRequest
		current   *persistedSecretRequest
		want      generateFields
	}{
		{"name only", generateRequest{Name: "router"}, nil,
			generateFields{Label: "router", EnvName: "GPTADMIN_SECRET"}},
		{"scope only labels by host", generateRequest{Scope: []string{"https://Router.Example/x"}}, nil,
			generateFields{Label: "router.example", EnvName: "GPTADMIN_SECRET", Scope: []string{"router.example"}}},
		{"everything given", generateRequest{Name: "router", Label: " Lab ", EnvName: "ENV_X", Account: "ops", Scope: []string{"a.example"}}, nil,
			generateFields{Label: "Lab", EnvName: "ENV_X", Account: "ops", Scope: []string{"a.example"}}},
		{"current supplies all but the name", generateRequest{Name: "router-admin"}, current,
			generateFields{Label: "Router", EnvName: "ROUTER_SECRET", Account: "admin", Scope: []string{"router.example"}}},
		{"caller scope wins, the rest from current", generateRequest{Name: "router-admin", Scope: []string{"other.example"}}, current,
			generateFields{Label: "Router", EnvName: "ROUTER_SECRET", Account: "admin", Scope: []string{"other.example"}}},
		{"caller label and env win", generateRequest{Name: "router-admin", Label: "New", EnvName: "NEW_ENV"}, current,
			generateFields{Label: "New", EnvName: "NEW_ENV", Account: "admin", Scope: []string{"router.example"}}},
		{"current without label falls back to name", generateRequest{Name: "router-admin"}, bare,
			generateFields{Label: "router-admin", EnvName: "GPTADMIN_SECRET", Scope: []string{"router.example"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := generateFieldsFor(tc.requested, tc.current)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("generateFieldsFor = %+v, want %+v", got, tc.want)
			}
		})
	}
}
