package originalenvelope

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"
)

func TestVerifiedOriginalEnvelopeRequiresExactLocalAuthority(t *testing.T) {
	ownerPub, ownerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authorPub, authorKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	foreignPub, foreignKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	expiry := at.Add(time.Hour)
	anchor := Anchor{Domain: "domain-a", Executor: "executor-a", Owner: PublicKey(ownerPub)}
	r := Rights{Domain: anchor.Domain, Executor: anchor.Executor, Subject: PublicKey(authorPub), Version: 7,
		Allow: []Permission{{Tool: "file", Action: "read"}}, EffectClasses: []string{"idempotent"}, NotAfter: &expiry}
	o := Operation{Domain: anchor.Domain, Executor: anchor.Executor, Subject: r.Subject, ID: [16]byte{0x61}, ClientSequence: 8,
		Tool: "file", Action: "read", Arguments: []byte("{\"path\":\"inert\"}")}
	signRights := func(r Rights) SignedRights {
		t.Helper()
		value, err := RightsSigningBytes(r)
		if err != nil {
			t.Fatal(err)
		}
		return SignedRights{r, ed25519.Sign(ownerKey, value)}
	}
	signOp := func(o Operation, key ed25519.PrivateKey) SignedOperation {
		t.Helper()
		hash, err := CommandHash(o)
		if err != nil {
			t.Fatal(err)
		}
		o.CommandHash = hash
		value, err := OperationSigningBytes(o)
		if err != nil {
			t.Fatal(err)
		}
		return SignedOperation{o, ed25519.Sign(key, value)}
	}
	rights := signRights(r)
	operation := signOp(o, authorKey)
	local := InstalledRights{SignedRights: rights, CurrentVersion: r.Version}
	exp := Expected{Subject: r.Subject, ID: o.ID, ClientSequence: o.ClientSequence, Tool: o.Tool, Action: o.Action, EffectClass: "idempotent", Arguments: o.Arguments}
	env := Envelope{rights, operation}
	got, err := Verify(at, anchor, local, exp, env)
	if err != nil || got.ID != o.ID || got.CommandHash != operation.Record.CommandHash || got.RightsVersion != 7 {
		t.Fatalf("genuine original request refused: %v", err)
	}
	expectDeny := func(name string, a Anchor, local InstalledRights, exp Expected, env Envelope, now time.Time) {
		t.Helper()
		if out, err := Verify(now, a, local, exp, env); !errors.Is(err, ErrDenied) || out != (Verified{}) {
			t.Fatalf("%s was admitted", name)
		}
	}
	wrongAnchor := anchor
	wrongAnchor.Domain = "different-domain"
	expectDeny("wrong domain", wrongAnchor, local, exp, env, at)
	wrongAnchor = anchor
	wrongAnchor.Executor = "other-executor"
	expectDeny("wrong executor", wrongAnchor, local, exp, env, at)
	wrong := exp
	wrong.ID[0]++
	expectDeny("wrong operation ID", anchor, local, wrong, env, at)
	wrong = exp
	wrong.ClientSequence++
	expectDeny("wrong sequence", anchor, local, wrong, env, at)
	wrong = exp
	wrong.EffectClass = "unknown"
	expectDeny("registered effect not granted", anchor, local, wrong, env, at)
	wrong = exp
	wrong.Ordered = true
	expectDeny("ordered coordinator gate is not implemented here", anchor, local, wrong, env, at)
	wrong = exp
	wrong.Subject = PublicKey(foreignPub)
	expectDeny("unbound original author", anchor, local, wrong, Envelope{rights, signOp(o, foreignKey)}, at)
	tampered := operation
	tampered.Record.Arguments = []byte("{\"path\":\"other\"}")
	expectDeny("changed command", anchor, local, exp, Envelope{rights, tampered}, at)
	changed := o
	changed.Arguments = tampered.Record.Arguments
	expectDeny("valid signature on a different command", anchor, local, exp, Envelope{rights, signOp(changed, authorKey)}, at)
	revoke := r
	revoke.Version++
	revoke.Allow = nil
	revoked := signRights(revoke)
	expectDeny("stale capability after revoke", anchor, InstalledRights{revoked, revoke.Version, false}, exp, env, at)
	expectDeny("empty higher grant", anchor, InstalledRights{revoked, revoke.Version, false}, exp, Envelope{revoked, operation}, at)
	expectDeny("expired rights", anchor, local, exp, env, expiry)
	if local.CurrentVersion != 7 || len(local.Record.Allow) != 1 || local.Record.Allow[0].Tool != "file" || env.Operation.Record.ID != o.ID {
		t.Fatal("verifier mutated installed authority or input")
	}
}
