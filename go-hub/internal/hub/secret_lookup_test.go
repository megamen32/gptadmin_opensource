package hub

import (
	"reflect"
	"testing"
)

// Table test for the scope lookup of secret_request (A4 of the marks work):
// NAME.new and NAME.old do not compete with NAME when NAME is among the found
// secrets of the same owner.
func TestCurrentOnlyCandidates(t *testing.T) {
	rec := func(ref, name, owner string) persistedSecretRequest {
		return persistedSecretRequest{Ref: ref, Name: name, OwnerFingerprint: owner}
	}
	refsOf := func(records []persistedSecretRequest) []string {
		var refs []string
		for _, record := range records {
			refs = append(refs, record.Ref)
		}
		return refs
	}
	cases := []struct {
		name  string
		found []persistedSecretRequest
		want  []string
	}{
		{"current beside new", []persistedSecretRequest{rec("cur", "router", "a"), rec("new", "router.new", "a")}, []string{"cur"}},
		{"current beside old", []persistedSecretRequest{rec("cur", "router", "a"), rec("old", "router.old", "a")}, []string{"cur"}},
		{"current beside new and old", []persistedSecretRequest{rec("cur", "router", "a"), rec("new", "router.new", "a"), rec("old", "router.old", "a")}, []string{"cur"}},
		{"names compare case-insensitively", []persistedSecretRequest{rec("cur", "Router", "a"), rec("new", "router.NEW", "a")}, []string{"cur"}},
		{"new alone stays a choice", []persistedSecretRequest{rec("new", "router.new", "a")}, []string{"new"}},
		{"new and old without current stay a choice", []persistedSecretRequest{rec("new", "router.new", "a"), rec("old", "router.old", "a")}, []string{"new", "old"}},
		{"current of another owner does not hide new", []persistedSecretRequest{rec("cur", "router", "b"), rec("new", "router.new", "a")}, []string{"cur", "new"}},
		{"unnamed secrets are kept", []persistedSecretRequest{rec("anon", "", "a"), rec("cur", "router", "a"), rec("new", "router.new", "a")}, []string{"anon", "cur"}},
		{"unrelated names are kept", []persistedSecretRequest{rec("cur", "router", "a"), rec("other", "switch.new", "a")}, []string{"cur", "other"}},
		{"empty input", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := refsOf(currentOnlyCandidates(tc.found))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("currentOnlyCandidates = %v, want %v", got, tc.want)
			}
		})
	}
}
