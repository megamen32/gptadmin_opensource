package originalenvelope

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"testing"
)

func TestRehearsalDecodePreservesRegisteredFixtureProjection(t *testing.T) {
	ownerPub, ownerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authorPub, authorKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rights := Rights{Domain: "local-test", Executor: "fixture-executor", Subject: PublicKey(authorPub), Version: 1,
		Allow: []Permission{{Tool: "fixture", Action: "create-once"}}, EffectClasses: []string{"idempotent"}}
	rightsBytes, err := RightsSigningBytes(rights)
	if err != nil {
		t.Fatal(err)
	}
	signedRights := SignedRights{Record: rights, Signature: ed25519.Sign(ownerKey, rightsBytes)}
	if _, err := AuthenticateRights(Anchor{Domain: rights.Domain, Executor: rights.Executor, Owner: PublicKey(ownerPub)}, signedRights); err != nil {
		t.Fatal(err)
	}
	args := []byte("{\"marker\":\"present\"}")
	op := Operation{Domain: rights.Domain, Executor: rights.Executor, Subject: rights.Subject, ID: [16]byte{0x71}, ClientSequence: 1, Tool: "fixture", Action: "create-once", Arguments: args}
	op.CommandHash, err = CommandHash(op)
	if err != nil {
		t.Fatal(err)
	}
	opBytes, err := OperationSigningBytes(op)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(Envelope{Rights: signedRights, Operation: SignedOperation{Record: op, Signature: ed25519.Sign(authorKey, opBytes)}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeRehearsalEnvelope(wire)
	if err != nil || got.Operation.Record.ID != op.ID || got.Operation.Record.Executor != op.Executor ||
		got.Operation.Record.Tool != op.Tool || got.Operation.Record.Action != op.Action || !bytes.Equal(got.Operation.Record.Arguments, args) {
		t.Fatal("strict fixture projection differs from signed fields")
	}
	for _, bad := range [][]byte{nil, append([]byte(" "), wire...), append(bytes.Clone(wire), byte('\n')),
		append([]byte("{\"unknown\":1,"), wire[1:]...)} {
		if _, err := DecodeRehearsalEnvelope(bad); err == nil {
			t.Fatal("non-canonical envelope accepted")
		}
	}
}
