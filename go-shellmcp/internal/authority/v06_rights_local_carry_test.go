package authority

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"os"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
)

func TestV06LocalCarryStoreRespectsPinnedOwnerAcrossReopen(t *testing.T) {
	pub, owner, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caller, peer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	anchor := originalenvelope.Anchor{Domain: "local", Executor: "local-node", Owner: originalenvelope.PublicKey(pub)}
	subject := originalenvelope.PublicKey(caller)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	open := func() *V06RightsStore {
		t.Helper()
		s, err := OpenV06Rights(dir, anchor, true)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	makeCarry := func(version uint64, allow []originalenvelope.Permission, key ed25519.PrivateKey) *v06RightsCarry {
		t.Helper()
		r := originalenvelope.Rights{Domain: anchor.Domain, Executor: anchor.Executor, Subject: subject, Version: version, Allow: allow}
		raw, err := originalenvelope.RightsSigningBytes(r)
		if err != nil {
			t.Fatal(err)
		}
		return &v06RightsCarry{Version: version, Digest: sha256.Sum256(raw), Rights: originalenvelope.SignedRights{Record: r, Signature: ed25519.Sign(key, raw)}}
	}
	s := open()
	allowed := makeCarry(1, []originalenvelope.Permission{{Tool: "fixture", Action: "read"}}, owner)
	if err := s.applyLocalCarry(subject, "other-node", allowed, sha256.Sum256); err != nil {
		t.Fatal(err)
	}
	before, _ := s.Read(anchor.Executor, subject)
	if before.CurrentVersion != 0 {
		t.Fatal("cross-recipient update was persisted")
	}
	if err := s.applyLocalCarry(subject, anchor.Executor, makeCarry(2, allowed.Rights.Record.Allow, peer), sha256.Sum256); !errors.Is(err, ErrDenied) {
		t.Fatalf("untrusted peer obtained owner rights: %v", err)
	}
	if err := s.applyLocalCarry(subject, anchor.Executor, allowed, sha256.Sum256); err != nil {
		t.Fatal(err)
	}
	got, err := s.Read(anchor.Executor, subject)
	if err != nil || got.CurrentVersion != 1 || len(got.Record.Allow) != 1 {
		t.Fatalf("legitimate owner update missing: %v", err)
	}
	if err := s.applyLocalCarry(subject, anchor.Executor, makeCarry(2, nil, owner), sha256.Sum256); err != nil {
		t.Fatal(err)
	}
	s = open()
	if err := s.applyLocalCarry(subject, anchor.Executor, allowed, sha256.Sum256); !errors.Is(err, ErrStale) {
		t.Fatalf("older owner update did not remain stale: %v", err)
	}
	ended, err := s.Read(anchor.Executor, subject)
	if err != nil || ended.CurrentVersion != 2 || len(ended.Record.Allow) != 0 || ended.Conflict {
		t.Fatalf("revocation not durable: %v", err)
	}
}
