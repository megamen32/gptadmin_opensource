package originalenvelope

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
	"github.com/zeebo/blake3"
)

// NativeArgvPermission is an explicit grant for unrestricted literal argv.
// A draft shell permission or an idempotent-only grant cannot authorize it.
const NativeArgvPermission = "bza-native-v1:literal_argv"

type NativeCommand struct {
	op    Operation
	argv  []string
	carry *NativeRightsCarry
}

func (c NativeCommand) Operation() Operation {
	op := c.op
	op.Arguments = bytes.Clone(op.Arguments)
	return op
}

func (c NativeCommand) Argv() []string { return slices.Clone(c.argv) }

// These closed JCS frames have only strings, arrays and fixed ASCII keys
// in lexicographic order. No arbitrary maps, numbers or raw JSON fragments.
type nativeArguments struct {
	Argv []string `json:"argv"`
}

type nativeRecord struct {
	Action   string             `json:"action"`
	Args     nativeArguments    `json:"args"`
	Sequence string             `json:"client_seq,omitempty"`
	Hash     string             `json:"command_hash,omitempty"`
	Domain   string             `json:"domain"`
	Executor string             `json:"executor"`
	ID       string             `json:"id,omitempty"`
	Profile  string             `json:"profile"`
	Rights   *NativeRightsCarry `json:"rights,omitempty"`
	Subject  string             `json:"subject"`
	Tool     string             `json:"tool"`
	Type     string             `json:"type"`
}

func nativeJSON(value any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(value) != nil {
		return nil
	}
	// encoding/json also quotes JS line separators. Skip escaped backslashes
	// so a literal six-character escape stays distinct from the code point.
	raw := bytes.TrimSuffix(b.Bytes(), []byte{'\n'})
	out := raw[:0]
	for len(raw) > 0 {
		switch {
		case bytes.HasPrefix(raw, []byte(`\\`)):
			out, raw = append(out, raw[:2]...), raw[2:]
		case bytes.HasPrefix(raw, []byte(`\u2028`)):
			out, raw = append(out, "\u2028"...), raw[6:]
		case bytes.HasPrefix(raw, []byte(`\u2029`)):
			out, raw = append(out, "\u2029"...), raw[6:]
		default:
			out, raw = append(out, raw[0]), raw[1:]
		}
	}
	return out
}

func nativeHex(dst []byte, text string) bool {
	if len(text) != hex.EncodedLen(len(dst)) {
		return false
	}
	_, err := hex.Decode(dst, []byte(text))
	return err == nil && hex.EncodeToString(dst) == text
}

// DecodeNative authenticates the author and exact bytes, never entitlement.
func DecodeNative(original []byte) (NativeCommand, error) {
	var wire struct {
		Operation string `json:"operation_b64"`
		Signature string `json:"signature_b64"`
	}
	if len(original) == 0 || !operationwire.OriginalCommandSizeAllowed(original) || json.Unmarshal(original, &wire) != nil || !bytes.Equal(nativeJSON(wire), original) {
		return NativeCommand{}, ErrDenied
	}
	b64 := base64.StdEncoding.Strict()
	raw, err := b64.DecodeString(wire.Operation)
	if err != nil || !utf8.Valid(raw) || b64.EncodeToString(raw) != wire.Operation {
		return NativeCommand{}, ErrDenied
	}
	sig, err := b64.DecodeString(wire.Signature)
	var r nativeRecord
	if err != nil || b64.EncodeToString(sig) != wire.Signature || json.Unmarshal(raw, &r) != nil || !bytes.Equal(nativeJSON(r), raw) ||
		r.Type != "bza/native-op-v1" || r.Profile != "native-shell-argv/jcs-1" || r.Tool != "shell_exec" || r.Action != "literal_argv" ||
		!validAtom(r.Domain) || !validAtom(r.Executor) || len(r.Args.Argv) == 0 {
		return NativeCommand{}, ErrDenied
	}
	seq, ok := operationwire.Sequence(r.Sequence)
	op := Operation{Domain: r.Domain, Executor: r.Executor, Tool: r.Tool, Action: r.Action, ClientSequence: seq, Arguments: nativeJSON(r.Args)}
	if !ok || !nativeHex(op.ID[:], r.ID) || op.ID == ([16]byte{}) || !nativeHex(op.Subject[:], r.Subject) || !nativeHex(op.CommandHash[:], r.Hash) ||
		!verifyEd25519ZIP215(op.Subject, raw, sig) {
		return NativeCommand{}, ErrDenied
	}
	// Rights are signed delivery context, never a new command or retry key.
	carry := r.Rights
	if carry != nil {
		if _, _, err := carry.decode(op); err != nil {
			return NativeCommand{}, ErrDenied
		}
	}
	r.Type, r.ID, r.Sequence, r.Hash, r.Rights = "bza/native-command-v1", "", "", "", nil
	if blake3.Sum256(nativeJSON(r)) != op.CommandHash {
		return NativeCommand{}, ErrDenied
	}
	return NativeCommand{op: op, argv: r.Args.Argv, carry: carry}, nil
}

func (c NativeCommand) Verify(at time.Time, anchor Anchor, installed InstalledRights) (Verified, error) {
	r, op := installed.Record, c.op
	if at.IsZero() || installed.Conflict || op.Subject != r.Subject || op.Domain != anchor.Domain || op.Executor != anchor.Executor ||
		r.Version != installed.CurrentVersion || r.NotAfter != nil && !at.Before(*r.NotAfter) ||
		!slices.Contains(r.Allow, Permission{Tool: "shell_exec", Action: NativeArgvPermission}) || !slices.Contains(r.EffectClasses, "unknown") {
		return Verified{}, ErrDenied
	}
	canonical, err := AuthenticateRights(anchor, installed.SignedRights)
	if err != nil || c.carry != nil && c.carry.Digest != rightsDigest(canonical) {
		return Verified{}, ErrDenied
	}
	return Verified{op.ID, op.ClientSequence, op.CommandHash, r.Version}, nil
}
