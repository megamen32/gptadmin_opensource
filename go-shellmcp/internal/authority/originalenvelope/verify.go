package originalenvelope

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"time"

	voi "github.com/oasisprotocol/curve25519-voi/primitives/ed25519"
	"github.com/zeebo/blake3"
)

// The research specifies signed fields, not wire bytes. These draft labels
// must not be used by production ingress or described as an interoperable
// encoding. Json boundary fields are typed; no unframed concatenation.
const draftRights = "bza/internal-json-draft-1/rights"
const draftOp = "bza/internal-json-draft-1/op"
const draftCommand = "bza/internal-json-draft-1/cmd"
const maxCanonicalArgs = 16 << 10

type signedRightsFrame struct {
	Type   string
	Record Rights
}

type signedOperationFrame struct {
	Type   string
	Record Operation
}

type commandFrame struct {
	Type, Domain, Executor string
	Subject                PublicKey
	Tool, Action           string
	CanonicalArgs          []byte
}

func validAtom(s string) bool {
	if len(s) == 0 || len(s) > 96 {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' ||
			b == '-' || b == '_' || b == '.' || b == ':') {
			return false
		}
	}
	return true
}

func validEffect(s string) bool {
	return s == "unknown" || s == "idempotent" || s == "transactional"
}

func canonicalRights(r Rights) (Rights, error) {
	if !validAtom(r.Domain) || !validAtom(r.Executor) || r.Subject == (PublicKey{}) || r.Version == 0 ||
		len(r.Allow) > 64 || len(r.EffectClasses) > 3 {
		return Rights{}, ErrDenied
	}
	r.Allow = append([]Permission{}, r.Allow...)
	slices.SortFunc(r.Allow, func(a, b Permission) int {
		if n := strings.Compare(a.Tool, b.Tool); n != 0 {
			return n
		}
		return strings.Compare(a.Action, b.Action)
	})
	for i, p := range r.Allow {
		if !validAtom(p.Tool) || !validAtom(p.Action) || i > 0 && p == r.Allow[i-1] {
			return Rights{}, ErrDenied
		}
	}
	r.EffectClasses = append([]string{}, r.EffectClasses...)
	slices.Sort(r.EffectClasses)
	for i, c := range r.EffectClasses {
		if !validEffect(c) || i > 0 && c == r.EffectClasses[i-1] {
			return Rights{}, ErrDenied
		}
	}
	if r.NotAfter != nil {
		t := r.NotAfter.UTC()
		if t.IsZero() || t.Year() > 9999 || t.Year() < 1 {
			return Rights{}, ErrDenied
		}
		r.NotAfter = &t
	}
	return r, nil
}

// RightsSigningBytes uses deterministic Go JSON, as the existing owner
// policy does, but with a distinct type and explicit v0.6 scope fields.
func RightsSigningBytes(r Rights) ([]byte, error) {
	r, err := canonicalRights(r)
	if err != nil {
		return nil, ErrDenied
	}
	return json.Marshal(signedRightsFrame{draftRights, r})
}

// This closed draft supports only a canonical Go JSON object. Re-encoding
// rejects duplicate keys, spacing differences, and alternative escape forms;
// numbers retain their lexical representation, not an RFC 8785 profile.
func validCanonicalArgs(raw []byte) bool {
	if len(raw) == 0 || len(raw) > maxCanonicalArgs || !json.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var object map[string]any
	if d.Decode(&object) != nil || object == nil {
		return false
	}
	encoded, err := json.Marshal(object)
	return err == nil && bytes.Equal(raw, encoded)
}

func CommandHash(op Operation) ([32]byte, error) {
	if !validAtom(op.Domain) || !validAtom(op.Executor) || op.Subject == (PublicKey{}) ||
		!validAtom(op.Tool) || !validAtom(op.Action) || !validCanonicalArgs(op.Arguments) {
		return [32]byte{}, ErrDenied
	}
	raw, err := json.Marshal(commandFrame{draftCommand, op.Domain, op.Executor, op.Subject, op.Tool, op.Action, op.Arguments})
	if err != nil {
		return [32]byte{}, ErrDenied
	}
	return blake3.Sum256(raw), nil
}

func OperationSigningBytes(op Operation) ([]byte, error) {
	if op.ID == ([16]byte{}) || op.ClientSequence == 0 {
		return nil, ErrDenied
	}
	cmd, err := CommandHash(op)
	if err != nil || cmd != op.CommandHash {
		return nil, ErrDenied
	}
	return json.Marshal(signedOperationFrame{draftOp, op})
}

func verifyEd25519ZIP215(key PublicKey, message, signature []byte) bool {
	return key != (PublicKey{}) && len(signature) == voi.SignatureSize &&
		voi.VerifyWithOptions(voi.PublicKey(key[:]), message, signature, &voi.Options{Verify: voi.VerifyOptionsZIP_215})
}

// AuthenticateRights verifies a complete record against the installed owner
// and scope. It does not evaluate expiry or grant any right: local storage
// must also accept a newer correctly signed empty or already expired record.
func AuthenticateRights(anchor Anchor, rights SignedRights) ([]byte, error) {
	if rights.Record.Domain != anchor.Domain || rights.Record.Executor != anchor.Executor {
		return nil, ErrDenied
	}
	canonical, err := RightsSigningBytes(rights.Record)
	if err != nil || !verifyEd25519ZIP215(anchor.Owner, canonical, rights.Signature) {
		return nil, ErrDenied
	}
	return canonical, nil
}

// Verify uses the already installed signed Rights as the independent
// authority snapshot. It does not import the envelope's Rights, reserve an
// operation, apply carry/roster, change the fence, or call any service. Exact
// registered ordered tools fail closed until a distinct coordinator gate.
func Verify(at time.Time, anchor Anchor, installed InstalledRights, exact Expected, envelope Envelope) (Verified, error) {
	op := envelope.Operation.Record
	r := installed.Record
	if at.IsZero() || anchor.Owner == (PublicKey{}) || installed.Conflict || exact.Ordered ||
		!validEffect(exact.EffectClass) || op.Domain != anchor.Domain || op.Executor != anchor.Executor ||
		op.Subject != exact.Subject || op.ID != exact.ID || op.ClientSequence != exact.ClientSequence ||
		op.Tool != exact.Tool || op.Action != exact.Action || !bytes.Equal(op.Arguments, exact.Arguments) ||
		r.Domain != anchor.Domain || r.Executor != anchor.Executor || r.Subject != op.Subject ||
		r.Version != installed.CurrentVersion || r.NotAfter != nil && !at.Before(*r.NotAfter) ||
		!slices.Contains(r.Allow, Permission{op.Tool, op.Action}) || !slices.Contains(r.EffectClasses, exact.EffectClass) {
		return Verified{}, ErrDenied
	}
	operationBytes, err := OperationSigningBytes(op)
	if err != nil || !verifyEd25519ZIP215(op.Subject, operationBytes, envelope.Operation.Signature) {
		return Verified{}, ErrDenied
	}
	localBytes, err := AuthenticateRights(anchor, installed.SignedRights)
	if err != nil {
		return Verified{}, ErrDenied
	}
	attached, err := AuthenticateRights(anchor, envelope.Rights)
	if err != nil || !bytes.Equal(attached, localBytes) {
		return Verified{}, ErrDenied
	}
	return Verified{op.ID, op.ClientSequence, op.CommandHash, r.Version}, nil
}
