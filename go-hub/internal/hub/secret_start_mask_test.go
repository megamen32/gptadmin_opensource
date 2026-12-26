package hub

import (
	"strings"
	"testing"
)

// A command is masked with what the vault knew when it started, also when the
// vault forgot a value or this process was replaced before the command ended.
func TestStartMaskOutlivesTheVaultAndTheProcess(t *testing.T) {
	s := newSecretTestServer(t)
	ref := createReadySecretForTest(t, s, "GONE", "fixture-forgotten")
	createReadySecretForTest(t, s, "SHORT", "42")
	createReadySecretForTest(t, s, "BINARY", "fixture-\xff\xfe-binary")
	s.shellJobs["job"] = &shellJob{ID: "job", SecretValues: []string{"7", "fixture-attached"}, echoLabels: map[string]string{"fixture-attached": "router-admin"}}
	const output = "fixture-forgotten fixture-attached fixture-\xff\xfe-binary 1427 42 later-value\n"
	mask := func(start ...[]byte) string {
		t.Helper()
		chunk, _, err := s.LocalOutputFilter("job", start...)
		if err != nil {
			t.Fatal(err)
		}
		text, _ := chunk(output, true)
		return text
	}
	before := mask()
	start, err := s.LocalOutputSecrets("job")
	if err != nil {
		t.Fatal(err)
	}
	if again := mask(start); again != before {
		t.Fatalf("the record changes the answer: %q, was %q", again, before)
	}
	delete(s.shellJobs, "job")
	if _, err := s.secretStore.Forget(ref.Ref, secretOwnerFingerprintValue("bearer:ctl")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mask(), "fixture-forgotten") {
		t.Fatal("the fixture did not forget the value")
	}
	if after := mask(start); after != before {
		t.Fatalf("masked %q at the end, %q at the start", after, before)
	}
	// What the vault learned meanwhile is masked too.
	createReadySecretForTest(t, s, "LATER", "later-value")
	if late := mask(start); strings.Contains(late, "later-value") || strings.Contains(late, "forgotten") {
		t.Fatalf("a value is shown: %q", late)
	}
	if _, _, err := s.LocalOutputFilter("job", []byte("{")); err == nil {
		t.Fatal("a broken record must withhold the output")
	}
}
