package connectionrights

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"testing"
	"time"
)

func testKeys(t *testing.T, secret string) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	key, err := SigningKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	return key, key.Public().(ed25519.PublicKey)
}

func TestEveryLeaderDerivesTheSamePinnedKey(t *testing.T) {
	_, first := testKeys(t, "shared")
	_, second := testKeys(t, "shared")
	_, other := testKeys(t, "different")
	if !first.Equal(second) || first.Equal(other) || KeyID(first) == KeyID(other) {
		t.Fatal("key does not depend on the shared secret alone")
	}
	if decoded, err := DecodeKey(EncodeKey(first)); err != nil || !decoded.Equal(first) {
		t.Fatalf("pinned key round trip: %v", err)
	}
	if _, err := SigningKey(""); err == nil {
		t.Fatal("an empty secret produced a signer")
	}
}

func TestSignedDecisionBindsMachinesTimeAndConnection(t *testing.T) {
	key, public := testKeys(t, "shared")
	now := time.Now()
	record, err := Issue(key, SubjectOf(KindOAuth, "chat"), 7, []string{"b", "a", "a", "машина 1"}, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := Encode(record)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(raw)
	if err != nil || Verify(public, decoded) != nil {
		t.Fatalf("decode or verify failed: %v", err)
	}
	for name, want := range map[string]bool{"a": true, "b": true, "машина 1": true, "c": false, "any": false, "": false} {
		if AllowsMachine(decoded, name) != want {
			t.Errorf("machine %q allowed = %v", name, !want)
		}
	}
	if Revoked(decoded) || Expired(decoded, now) || !Expired(decoded, now.Add(time.Hour)) {
		t.Fatal("wrong state or expiry")
	}
	if SubjectOf(KindOAuth, "chat") == SubjectOf(KindToken, "chat") {
		t.Fatal("two kinds of connection share one subject")
	}
	decoded.Record.Subject = SubjectOf(KindOAuth, "other")
	if Verify(public, decoded) == nil {
		t.Fatal("a decision moved to another connection")
	}
}

func TestMachineNamedAnyIsNotEveryMachine(t *testing.T) {
	key, _ := testKeys(t, "shared")
	record, err := Issue(key, SubjectOf(KindHub, "internal"), 1, []string{"any"}, time.Now().Add(time.Hour))
	if err != nil || AllowsMachine(record, "a") || !AllowsMachine(record, "any") {
		t.Fatalf("a machine called any widened access: %v", err)
	}
}

func TestLongMachineListIsRefusedNotWidened(t *testing.T) {
	key, _ := testKeys(t, "shared")
	var machines []string
	for i := range 65 {
		machines = append(machines, fmt.Sprintf("m-%d", i))
	}
	if _, err := Issue(key, SubjectOf(KindToken, "t"), 1, machines, time.Now().Add(time.Hour)); !errors.Is(err, ErrTooManyMachines) {
		t.Fatalf("err = %v", err)
	}
}

func TestVersionNeverMovesBackAndGenerationWins(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	first := Version(5, at, 0)
	if Version(5, at, first) <= first || Version(5, at.Add(-time.Hour), first) <= first {
		t.Fatal("version moved back")
	}
	if Version(6, at.Add(-time.Hour), 0) <= Version(5, at.Add(time.Hour), 0) {
		t.Fatal("an older generation outranked a newer one")
	}
}

func TestTokenPayloadSignatureCatchesChanges(t *testing.T) {
	key, public := testKeys(t, "shared")
	_, other := testKeys(t, "different")
	signature, err := SignPayload(key, "payload")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPayload(public, "payload", signature) || VerifyPayload(public, "payloaD", signature) ||
		VerifyPayload(other, "payload", signature) || VerifyPayload(public, "payload", "") {
		t.Fatal("wrong token payload decision")
	}
}

func TestConnectionWithoutMachinesIsNotRevoked(t *testing.T) {
	key, _ := testKeys(t, "shared")
	record, err := Issue(key, SubjectOf(KindOAuth, "hub only"), 1, []string{NoMachine}, time.Now().Add(time.Hour))
	if err != nil || Revoked(record) || AllowsMachine(record, "a") || AllowsMachine(record, NoMachine) {
		t.Fatalf("wrong decision: %v", err)
	}
	if !Grants(record, []string{NoMachine}) || Grants(record, []string{"a"}) || Grants(record, nil) {
		t.Fatal("wrong machine comparison")
	}
}
