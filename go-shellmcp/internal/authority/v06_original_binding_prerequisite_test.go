package authority

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func TestLegacyGrantCannotStandInForAnAuthorPublicKey(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ownerPub, ownerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authorPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a, err := OpenSigned(dir, ExplicitTrust{Owner: "owner", Executor: "executor", OwnerPublicKey: ownerPub, Coordinators: []string{"coordinator"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	p := Policy{Owner: "owner", Executor: "executor", Subject: "opaque-client", Version: 1, Rights: []string{"shell.exec"}}
	wire, err := PolicySigningBytes(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ApplyPolicy(SignedPolicy{Record: p, Signature: ed25519.Sign(ownerKey, wire)}); err != nil {
		t.Fatal(err)
	}
	f := Fence{Owner: "owner", Executor: "executor", Coordinator: "coordinator", Epoch: 1}
	wire, err = FenceSigningBytes(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ApplyFence(SignedFence{Record: f, Signature: ed25519.Sign(ownerKey, wire)}); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "owner-policy-fence", "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	request := Attempt{Owner: p.Owner, Executor: p.Executor, Subject: hex.EncodeToString(authorPub), Coordinator: f.Coordinator, Epoch: f.Epoch, Right: "shell.exec"}
	if err := a.Admit(f.Coordinator, request, func(Attempt) error { return nil }, func(Attempt) error {
		t.Fatal("an arbitrary author key was admitted using an opaque subject grant")
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected denial: %v", err)
	}
	if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(after, before) {
		t.Fatal("unbound original author changed installed rights")
	}
}

// Opt-in deliberate RED for the current legacy signed representation. This
// is a schema/trust prerequisite, not a claim about v0.6 executable admission.
func TestLegacySignedGrantLacksV06OriginalAuthorBinding(t *testing.T) {
	if os.Getenv("GPTADMIN_TEST_V06_ORIGINAL_BINDING_RED") != "1" {
		t.Skip("explicitly opt in to the currently red full v0.6 Rights prerequisite")
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := Policy{Owner: "owner", Executor: "executor", Subject: "opaque-client", Version: 1, Rights: []string{"shell.exec"}}
	wire, err := PolicySigningBytes(p)
	if err != nil || !ed25519.Verify(pub, wire, ed25519.Sign(key, wire)) {
		t.Fatal("failed to construct a valid legacy owner-signed record")
	}
	var shape struct {
		Record map[string]json.RawMessage
	}
	if err := json.Unmarshal(wire, &shape); err != nil {
		t.Fatal(err)
	}
	var missing []string
	for _, key := range []string{"domain_id", "subject_pk", "effect_classes"} {
		if len(shape.Record[key]) == 0 {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	if len(missing) != 0 {
		t.Fatalf("legacy signature authenticates no full v0.6 Rights record; missing signed fields: %v", missing)
	}
	t.Fatal("legacy representation changed; verify key/trust provenance and effect semantics before accepting it")
}
