package authority

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
)

func TestV06RightsCarryRequiresAuthenticatedCompleteMonotonicSnapshot(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	subject, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	anchor := originalenvelope.Anchor{Domain: "local", Executor: "local-node", Owner: originalenvelope.PublicKey(pub)}
	who := originalenvelope.PublicKey(subject)
	newCarry := func(version uint64, actions []originalenvelope.Permission) *v06RightsCarry {
		t.Helper()
		record := originalenvelope.Rights{Domain: anchor.Domain, Executor: anchor.Executor, Subject: who, Version: version, Allow: actions}
		body, err := originalenvelope.RightsSigningBytes(record)
		if err != nil {
			t.Fatal(err)
		}
		return &v06RightsCarry{Version: version, Digest: sha256.Sum256(body),
			Rights: originalenvelope.SignedRights{Record: record, Signature: ed25519.Sign(key, body)}}
	}
	decide := func(prior originalenvelope.InstalledRights, target string, carry *v06RightsCarry) (originalenvelope.InstalledRights, bool, error) {
		return mergeV06RightsCarry(anchor, who, prior, target, carry, sha256.Sum256)
	}
	allow := []originalenvelope.Permission{{Tool: "fixture", Action: "read"}}
	initial := newCarry(2, allow)
	installed, changed, err := decide(originalenvelope.InstalledRights{}, anchor.Executor, initial)
	if err != nil || !changed || installed.CurrentVersion != 2 {
		t.Fatal("complete local carry refused")
	}
	otherDigest := *initial
	otherDigest.Digest[0] ^= 1
	otherVersion := *initial
	otherVersion.Version++
	corrupt := *initial
	corrupt.Rights.Signature = append([]byte(nil), corrupt.Rights.Signature...)
	corrupt.Rights.Signature[0] ^= 1
	for _, tc := range []struct {
		name, target string
		carry        *v06RightsCarry
		want         error
	}{
		{"legacy absent", anchor.Executor, nil, nil},
		{"other target", "different-node", initial, nil},
		{"same duplicate", anchor.Executor, initial, nil},
		{"wrong digest", anchor.Executor, &otherDigest, ErrDenied},
		{"wrong advertised version", anchor.Executor, &otherVersion, ErrDenied},
		{"bad owner signature", anchor.Executor, &corrupt, ErrDenied},
		{"stale version", anchor.Executor, newCarry(1, allow), ErrStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, changed, err := decide(installed, tc.target, tc.carry)
			if changed || next.CurrentVersion != 2 || next.Conflict || !errors.Is(err, tc.want) {
				t.Fatal("invalid or duplicate carry changed state")
			}
		})
	}
	conflict, changed, err := decide(installed, anchor.Executor, newCarry(2, nil))
	if !changed || !conflict.Conflict || !errors.Is(err, ErrConflict) {
		t.Fatal("authenticated conflict did not fail closed")
	}
	revoked, changed, err := decide(conflict, anchor.Executor, newCarry(3, nil))
	if err != nil || !changed || revoked.CurrentVersion != 3 || revoked.Conflict || len(revoked.Record.Allow) != 0 {
		t.Fatal("newer signed complete revocation not applied")
	}
}
