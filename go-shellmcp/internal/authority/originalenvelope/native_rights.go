package originalenvelope

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strconv"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

// NativeRightsCarry is inside the author's signed operation. Only the local
// owner anchor can authenticate the enclosed grant or revocation.
type NativeRightsCarry struct {
	Digest    string `json:"digest_sha256"`
	Recipient string `json:"recipient"`
	Signed    string `json:"signed_rights_b64"`
	Version   string `json:"version"`
}

func rightsDigest(canonical []byte) string {
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:])
}

func DecodeSignedRights(raw []byte) (SignedRights, error) {
	var signed SignedRights
	if json.Unmarshal(raw, &signed) != nil {
		return SignedRights{}, ErrDenied
	}
	// Reject duplicate fields and truncated or padded fixed-size subject keys.
	var compact bytes.Buffer
	encoded, err := json.Marshal(signed)
	if err != nil || json.Compact(&compact, raw) != nil || !bytes.Equal(encoded, compact.Bytes()) {
		return SignedRights{}, ErrDenied
	}
	return signed, nil
}

func NewNativeRightsCarry(anchor Anchor, subject PublicKey, raw []byte) (*NativeRightsCarry, error) {
	if !operationwire.OriginalCommandSizeAllowed(raw) || anchor.Owner == (PublicKey{}) {
		return nil, ErrDenied
	}
	signed, err := DecodeSignedRights(raw)
	if err != nil || signed.Record.Subject != subject {
		return nil, ErrDenied
	}
	canonical, err := AuthenticateRights(anchor, signed)
	if err != nil {
		return nil, ErrDenied
	}
	encoded, err := json.Marshal(signed)
	if err != nil {
		return nil, err
	}
	return &NativeRightsCarry{Digest: rightsDigest(canonical), Recipient: anchor.Executor,
		Signed: base64.StdEncoding.EncodeToString(encoded), Version: strconv.FormatUint(signed.Record.Version, 10)}, nil
}

func (c NativeRightsCarry) decode(op Operation) (SignedRights, [32]byte, error) {
	var digest [32]byte
	raw, err := base64.StdEncoding.Strict().DecodeString(c.Signed)
	if err != nil || base64.StdEncoding.EncodeToString(raw) != c.Signed || !nativeHex(digest[:], c.Digest) {
		return SignedRights{}, [32]byte{}, ErrDenied
	}
	signed, err := DecodeSignedRights(raw)
	r := signed.Record
	if err != nil || r.Domain != op.Domain || r.Subject != op.Subject || r.Executor != op.Executor || c.Recipient != op.Executor ||
		c.Version != strconv.FormatUint(r.Version, 10) {
		return SignedRights{}, [32]byte{}, ErrDenied
	}
	canonical, err := RightsSigningBytes(r)
	if err != nil || sha256.Sum256(canonical) != digest {
		return SignedRights{}, [32]byte{}, ErrDenied
	}
	return signed, digest, nil
}

func (c NativeCommand) CarriedRights() (SignedRights, [32]byte, bool, error) {
	if c.carry == nil {
		return SignedRights{}, [32]byte{}, false, nil
	}
	signed, digest, err := c.carry.decode(c.op)
	return signed, digest, true, err
}
