// Package nativev1wire is a standalone QA-only signed-record test seam.
// Verified records are evidence of pinned identity and bytes, not authorization.
package nativev1wire

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	jcs "github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
	voi "github.com/oasisprotocol/curve25519-voi/primitives/ed25519"
	"github.com/zeebo/blake3"
)

const opLabel = "bza/native-op-v1"
const commandLabel = "bza/native-command-v1"
const profile = "native-shell-argv/jcs-1"

var errDenied = errors.New("native v1 signed record did not match the pinned QA fixture")

type record struct {
	Type        string          `json:"type"`
	Profile     string          `json:"profile"`
	Domain      string          `json:"domain"`
	Executor    string          `json:"executor"`
	Subject     string          `json:"subject"`
	Tool        string          `json:"tool"`
	Action      string          `json:"action"`
	ID          string          `json:"id"`
	Sequence    string          `json:"client_seq"`
	CommandHash string          `json:"command_hash"`
	Args        json.RawMessage `json:"args"`
}

// TrustedExpected must be assembled from the independent authenticated
// fixture principal's provisioned bindings and selected registered action.
// It must never be populated from the presented envelope.
type TrustedExpected struct {
	Subject          [32]byte
	Domain, Executor string
	ID               [16]byte
	Sequence         uint64
	CanonicalArgs    []byte
}

// VerifiedNativeV1 identifies exact signed command semantics only.
// There is no entitlement, Rights installation, dispatch or custody here.
type VerifiedNativeV1 struct {
	subject          [32]byte
	domain, executor string
	id               [16]byte
	seq              uint64
	digest           [32]byte
	argv             []string
	args             []byte
}

func (v VerifiedNativeV1) SubjectKey() [32]byte    { return v.subject }
func (v VerifiedNativeV1) Domain() string          { return v.domain }
func (v VerifiedNativeV1) Executor() string        { return v.executor }
func (v VerifiedNativeV1) ID() [16]byte            { return v.id }
func (v VerifiedNativeV1) Sequence() uint64        { return v.seq }
func (v VerifiedNativeV1) CommandDigest() [32]byte { return v.digest }
func (v VerifiedNativeV1) Argv() []string          { return append([]string(nil), v.argv...) }
func (v VerifiedNativeV1) CanonicalArgs() []byte   { return bytes.Clone(v.args) }

func canonical(value any) []byte {
	b, e := json.Marshal(value)
	if e != nil {
		return nil
	}
	out, e := jcs.Transform(b)
	if e != nil {
		return nil
	}
	return out
}

// FixtureCanonicalRecord lets the isolated producer compare independent JCS encoders.
func FixtureCanonicalRecord(raw []byte) []byte {
	var r record
	if json.Unmarshal(raw, &r) != nil {
		return nil
	}
	return canonical(r)
}

func digest(r record) [32]byte {
	b := canonical(map[string]any{"type": commandLabel, "profile": r.Profile, "domain": r.Domain, "executor": r.Executor,
		"subject": r.Subject, "tool": r.Tool, "action": r.Action, "args": r.Args})
	return blake3.Sum256(b)
}

// FixtureCommandDigest computes the existing BLAKE3 frame for the test signer.
func FixtureCommandDigest(raw []byte) string {
	var r record
	if json.Unmarshal(raw, &r) != nil {
		return ""
	}
	d := digest(r)
	return hex.EncodeToString(d[:])
}

func parseArgs(raw []byte) ([]string, bool) {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || len(obj) != 1 {
		return nil, false
	}
	a, ok := obj["argv"].([]any)
	if !ok || len(a) < 1 || len(a) > 256 {
		return nil, false
	}
	argv := make([]string, 0, len(a))
	for _, v := range a {
		s, ok := v.(string)
		if !ok || strings.ContainsRune(s, 0) {
			return nil, false
		}
		argv = append(argv, s)
	}
	// This narrow build-time fixture is intentionally not an arbitrary command codec.
	if len(argv) != 3 || argv[0] != "printf" || argv[1] != "%s" || argv[2] != "v06 <& café\n🌍" {
		return nil, false
	}
	return argv, true
}

// VerifySignedRecord only verifies the exact signed semantic record.
// A caller must separately enforce owner Rights, local ACL, and ordering.
func VerifySignedRecord(raw, signature []byte, expected TrustedExpected) (VerifiedNativeV1, error) {
	var zero VerifiedNativeV1
	var r record
	if len(raw) == 0 || len(raw) > 16384 || !utf8.Valid(raw) || len(signature) != 64 ||
		expected.Subject == ([32]byte{}) || expected.ID == ([16]byte{}) || expected.Sequence == 0 ||
		expected.Domain == "" || expected.Executor == "" || json.Unmarshal(raw, &r) != nil ||
		!bytes.Equal(canonical(r), raw) ||
		r.Type != opLabel || r.Profile != profile || r.Tool != "shell_exec" || r.Action != "literal_argv" ||
		r.Domain != expected.Domain || r.Executor != expected.Executor ||
		r.Subject != hex.EncodeToString(expected.Subject[:]) || r.ID != hex.EncodeToString(expected.ID[:]) ||
		r.Sequence != strconv.FormatUint(expected.Sequence, 10) || !bytes.Equal(r.Args, expected.CanonicalArgs) {
		return zero, errDenied
	}
	argv, ok := parseArgs(r.Args)
	if !ok {
		return zero, errDenied
	}
	d := digest(r)
	if r.CommandHash != hex.EncodeToString(d[:]) ||
		!voi.VerifyWithOptions(voi.PublicKey(expected.Subject[:]), raw, signature, &voi.Options{Verify: voi.VerifyOptionsZIP_215}) {
		return zero, errDenied
	}
	return VerifiedNativeV1{expected.Subject, r.Domain, r.Executor, expected.ID, expected.Sequence, d, argv, bytes.Clone(r.Args)}, nil
}

// VerifyOuterEnvelope reads only the agreed tagged-QA JCS envelope.
// The caller must independently bind transport request ID to expected.ID;
// success is proof of signed bytes and pinned identity, never an ACL grant.
func VerifyOuterEnvelope(raw []byte, expected TrustedExpected) (VerifiedNativeV1, error) {
	var envelope struct {
		Operation string `json:"operation_b64"`
		Signature string `json:"signature_b64"`
	}
	if len(raw) == 0 || len(raw) > 16384 || !utf8.Valid(raw) || json.Unmarshal(raw, &envelope) != nil ||
		!bytes.Equal(canonical(envelope), raw) {
		return VerifiedNativeV1{}, errDenied
	}
	operation, opErr := base64.StdEncoding.Strict().DecodeString(envelope.Operation)
	signature, sigErr := base64.StdEncoding.Strict().DecodeString(envelope.Signature)
	if opErr != nil || sigErr != nil || len(operation) == 0 || len(signature) != 64 ||
		base64.StdEncoding.EncodeToString(operation) != envelope.Operation ||
		base64.StdEncoding.EncodeToString(signature) != envelope.Signature {
		return VerifiedNativeV1{}, errDenied
	}
	return VerifySignedRecord(operation, signature, expected)
}
