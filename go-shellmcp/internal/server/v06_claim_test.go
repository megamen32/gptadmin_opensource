package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func TestLocalV06RightsAndDurableClaimOrderAcrossRestart(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux isolated protected journal")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), OperationSequenceV1: true, ReplayWindow: time.Minute, DisableSelfUpdate: true}
	s := New(cfg)
	defer func() { s.Close() }()
	ownerPub, ownerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authorPub, authorKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	anchor := originalenvelope.Anchor{Domain: "domain-a", Executor: s.identity.ServerID, Owner: originalenvelope.PublicKey(ownerPub)}
	subject := originalenvelope.PublicKey(authorPub)
	a, err := authority.OpenV06Rights(dir, anchor, true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := authority.OpenV06Rights(dir, anchor, true)
	if err != nil {
		t.Fatal(err)
	}
	r := originalenvelope.Rights{Domain: anchor.Domain, Executor: anchor.Executor, Subject: subject, Version: 1,
		Allow: []originalenvelope.Permission{{Tool: "file", Action: "append-test-marker"}}, EffectClasses: []string{"unknown"}}
	signR := func(r originalenvelope.Rights) originalenvelope.SignedRights {
		t.Helper()
		w, err := originalenvelope.RightsSigningBytes(r)
		if err != nil {
			t.Fatal(err)
		}
		return originalenvelope.SignedRights{Record: r, Signature: ed25519.Sign(ownerKey, w)}
	}
	op := originalenvelope.Operation{Domain: r.Domain, Executor: r.Executor, Subject: subject, ID: [16]byte{0x42}, ClientSequence: 8,
		Tool: "file", Action: "append-test-marker", Arguments: []byte("{\"value\":\"x\"}")}
	op.CommandHash, err = originalenvelope.CommandHash(op)
	if err != nil {
		t.Fatal(err)
	}
	bits, err := originalenvelope.OperationSigningBytes(op)
	if err != nil {
		t.Fatal(err)
	}
	original := originalenvelope.SignedOperation{Record: op, Signature: ed25519.Sign(authorKey, bits)}
	want := originalenvelope.Expected{Subject: subject, ID: op.ID, ClientSequence: op.ClientSequence, Tool: op.Tool, Action: op.Action, EffectClass: "unknown", Arguments: op.Arguments}
	allowed := signR(r)
	if err := a.Apply(anchor.Executor, allowed); err != nil {
		t.Fatal(err)
	}
	revoke := r
	revoke.Version = 2
	revoke.Allow = nil
	// Separate store handles serialize on the same real Rights lock.
	revoked := make(chan error, 1)
	firstRevoke := signR(revoke)
	go func() { revoked <- b.Apply(anchor.Executor, firstRevoke) }()
	if err := <-revoked; err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	denied := func(v originalenvelope.Verified, command originalenvelope.Operation) hub.TaskResult {
		t.Error("effect ran after denial")
		return hub.TaskResult{}
	}
	if _, err := s.performLocalV06Claim(ctx, a, want, originalenvelope.Envelope{Rights: allowed, Operation: original}, "denied-first", denied); !errors.Is(err, authority.ErrDenied) {
		t.Fatalf("expected old rights to deny before claim: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "shellmcp-operations")); !os.IsNotExist(err) {
		t.Fatal("revocation-before-admission wrote or opened a journal claim")
	}

	r.Version = 3
	allowed = signR(r)
	if err := a.Apply(anchor.Executor, allowed); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	type result struct {
		receipt hub.TaskResult
		err     error
	}
	finished := make(chan result, 1)
	effectPath := filepath.Join(dir, "effect")
	go func() {
		out, err := s.performLocalV06Claim(ctx, a, want, originalenvelope.Envelope{Rights: allowed, Operation: original}, "original-receipt",
			func(got originalenvelope.Verified, cmd originalenvelope.Operation) hub.TaskResult {
				close(started)
				<-release
				if got.ID != op.ID || string(cmd.Arguments) != string(op.Arguments) {
					t.Error("effect received another operation")
				}
				f, err := os.OpenFile(effectPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Error(err)
					return hub.TaskResult{}
				}
				_, err = f.WriteString("x")
				if err != nil {
					t.Error(err)
				}
				if err := f.Close(); err != nil {
					t.Error(err)
				}
				return hub.TaskResult{Result: "original-receipt-result"}
			})
		finished <- result{out, err}
	}()
	select {
	case <-started:
	case out := <-finished:
		t.Fatalf("admission rejected before effect: %v", out.err)
	case <-time.After(5 * time.Second):
		t.Fatal("durable admission blocked")
	}
	revoke.Version = 4
	update := signR(revoke)
	go func() { revoked <- b.Apply(anchor.Executor, update) }()
	select {
	case err := <-revoked:
		if err != nil {
			t.Fatalf("revocation was blocked by the admitted effect: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Rights lock was held during the effect")
	}
	if _, err := os.Stat(effectPath); !os.IsNotExist(err) {
		t.Fatal("effect ran before release barrier")
	}
	close(release)
	out := <-finished
	if out.err != nil || out.receipt.Result != "original-receipt-result" {
		t.Fatalf("already admitted effect was lost: %v", out.err)
	}
	s.Close()
	s = New(cfg)
	a, err = authority.OpenV06Rights(dir, anchor, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.performLocalV06Claim(ctx, a, want, originalenvelope.Envelope{Rights: allowed, Operation: original}, "revoked-retry", denied); !errors.Is(err, authority.ErrDenied) {
		t.Fatalf("restart restored old permission: %v", err)
	}
	r.Version = 5
	allowed = signR(r)
	if err := a.Apply(anchor.Executor, allowed); err != nil {
		t.Fatal(err)
	}
	replay, err := s.performLocalV06Claim(ctx, a, want, originalenvelope.Envelope{Rights: allowed, Operation: original}, "new-receipt-same-op", denied)
	if err != nil || replay.Result != "original-receipt-result" {
		t.Fatalf("original journal result unavailable: %v", err)
	}
	raw, err := os.ReadFile(effectPath)
	if err != nil || string(raw) != "x" {
		t.Fatal("same signed operation did not have exactly one effect")
	}

	// Inject lost completion after a second valid durable claim and effect.
	// Restore the storage path only after it has caused the first call to
	// return UNKNOWN. An executor restart must not replay that effect.
	op.ID[0]++
	op.ClientSequence++
	waitWant := want
	waitWant.ID, waitWant.ClientSequence = op.ID, op.ClientSequence
	newBits, err := originalenvelope.OperationSigningBytes(op)
	if err != nil {
		t.Fatal(err)
	}
	second := originalenvelope.Envelope{Rights: allowed, Operation: originalenvelope.SignedOperation{Record: op, Signature: ed25519.Sign(authorKey, newBits)}}
	backup := filepath.Join(dir, "retained-outbox")
	uncertainEffect := filepath.Join(dir, "uncertain-effect")
	_, err = s.performLocalV06Claim(ctx, a, waitWant, second, "lost-receipt", func(originalenvelope.Verified, originalenvelope.Operation) hub.TaskResult {
		if err := os.WriteFile(uncertainEffect, []byte("x"), 0600); err != nil {
			t.Error(err)
		}
		if err := os.Rename(cfg.OutboxDir, backup); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(cfg.OutboxDir, []byte("unwritable-as-directory"), 0600); err != nil {
			t.Error(err)
		}
		return hub.TaskResult{Result: "must-not-report-without-durable-receipt"}
	})
	if !errors.Is(err, errV06OutcomeUnverified) {
		t.Fatalf("lost completion was not reported as unverified: %v", err)
	}
	if err := os.Remove(cfg.OutboxDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, cfg.OutboxDir); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = New(cfg)
	if _, err := s.performLocalV06Claim(ctx, a, waitWant, second, "lost-receipt-retry", denied); !errors.Is(err, errV06OutcomeUnverified) {
		t.Fatalf("ambiguous retry was not left unverified: %v", err)
	}
	if raw, err := os.ReadFile(uncertainEffect); err != nil || string(raw) != "x" {
		t.Fatal("ambiguous first execution changed on recovery")
	}
}
