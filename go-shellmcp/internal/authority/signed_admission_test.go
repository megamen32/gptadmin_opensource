package authority_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
)

func TestSignedOwnerPolicyAdmissionKeepsExistingDenials(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, otherPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	check := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	trust := authority.ExplicitTrust{Owner: "owner", Executor: "executor", OwnerPublicKey: pub, Coordinators: []string{"node-a", "node-b"}}
	_, err = authority.OpenSigned(dir, trust, false)
	check(err, authority.ErrDisabled)
	noKey := trust
	noKey.OwnerPublicKey = nil
	_, err = authority.OpenSigned(dir, noKey, true)
	check(err, authority.ErrDenied)
	a, err := authority.OpenSigned(dir, trust, true)
	check(err, nil)
	policy := authority.Policy{Owner: "owner", Executor: "executor", Subject: "client", Version: 1, Rights: []string{"write", "read"}}
	fence := authority.Fence{Owner: "owner", Executor: "executor", Coordinator: "node-a", Epoch: 1}
	signPolicy := func(p authority.Policy, key ed25519.PrivateKey) authority.SignedPolicy {
		t.Helper()
		b, err := authority.PolicySigningBytes(p)
		check(err, nil)
		return authority.SignedPolicy{Record: p, Signature: ed25519.Sign(key, b)}
	}
	signFence := func(f authority.Fence) authority.SignedFence {
		t.Helper()
		b, err := authority.FenceSigningBytes(f)
		check(err, nil)
		return authority.SignedFence{Record: f, Signature: ed25519.Sign(private, b)}
	}
	original := signPolicy(policy, private)
	zero := new(authority.Admission)
	check(zero.ApplyPolicy(original), authority.ErrDenied)
	check(zero.ApplyFence(signFence(fence)), authority.ErrDenied)
	check(a.ApplyPolicy(signPolicy(policy, otherPrivate)), authority.ErrDenied)
	check(a.ApplyPolicy(authority.SignedPolicy{Record: policy, Signature: signFence(fence).Signature}), authority.ErrDenied)
	check(a.ApplyFence(authority.SignedFence{Record: fence, Signature: original.Signature}), authority.ErrDenied)
	fenceBytes, err := authority.FenceSigningBytes(fence)
	check(err, nil)
	check(a.ApplyFence(authority.SignedFence{Record: fence, Signature: ed25519.Sign(otherPrivate, fenceBytes)}), authority.ErrDenied)

	for _, change := range []func(*authority.Policy){
		func(p *authority.Policy) { p.Owner = "foreign" },
		func(p *authority.Policy) { p.Executor = "other-executor" },
		func(p *authority.Policy) { p.Subject = "other-client" },
		func(p *authority.Policy) { p.Version++ },
		func(p *authority.Policy) { p.Rights = []string{"write"} },
	} {
		tampered := original
		change(&tampered.Record)
		check(a.ApplyPolicy(tampered), authority.ErrDenied)
	}
	check(a.ApplyPolicy(original), nil)
	check(a.ApplyPolicy(original), nil)
	check(a.ApplyFence(signFence(fence)), nil)
	effects := 0
	reserve := func(authority.Attempt) error { effects++; return nil }
	allow := func(authority.Attempt) error { return nil }
	priorDenied := errors.New("existing policy denied")
	req := authority.Attempt{Owner: "owner", Executor: "executor", Subject: "client", Coordinator: "node-a", Epoch: 1, Right: "read"}
	check(a.Admit("node-a", req, nil, reserve), authority.ErrDenied)
	check(a.Admit("node-a", req, func(authority.Attempt) error { return priorDenied }, reserve), priorDenied)
	check(a.Admit("unknown", req, allow, reserve), authority.ErrDenied)
	check(a.Admit("node-a", req, func(checked authority.Attempt) error {
		if checked != req {
			t.Fatal("existing authorizer received a different request")
		}
		return nil
	}, func(reserved authority.Attempt) error {
		if reserved != req {
			t.Fatal("reservation did not match the authorized request")
		}
		return reserve(reserved)
	}), nil)
	conflict := policy
	conflict.Rights = []string{"write"}
	check(a.ApplyPolicy(signPolicy(conflict, private)), authority.ErrConflict)
	a, err = authority.OpenSigned(dir, trust, true)
	check(err, nil)
	check(a.ApplyPolicy(original), authority.ErrConflict)
	check(a.Admit("node-a", req, allow, reserve), authority.ErrDenied)
	policy.Version++
	policy.Rights = nil
	check(a.ApplyPolicy(signPolicy(policy, private)), nil)
	check(a.ApplyPolicy(original), authority.ErrStale)
	fence.Epoch, fence.Coordinator = 2, "node-b"
	check(a.ApplyFence(signFence(fence)), nil)
	check(a.ApplyFence(signFence(authority.Fence{Owner: "owner", Executor: "executor", Coordinator: "node-a", Epoch: 1})), authority.ErrStale)
	check(a.Admit("node-a", req, allow, reserve), authority.ErrDenied)
	req.Epoch, req.Coordinator = 2, "node-b"
	check(a.Admit("node-b", req, allow, reserve), authority.ErrDenied)
	if effects != 1 {
		t.Fatalf("existing reservation was changed or rejected admissions ran: %d", effects)
	}
	wrong := trust
	wrong.OwnerPublicKey = other
	_, err = authority.OpenSigned(dir, wrong, true)
	check(err, authority.ErrDenied)
}
