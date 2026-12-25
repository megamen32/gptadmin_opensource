package connectionrights

import (
	"crypto/ed25519"
	"encoding/base64"
)

// TokenHeader is the access token header field that lets a node without the
// token secret verify who issued the token. Older nodes ignore it and keep
// checking the ordinary token signature, which covers the header too. It lives
// in the header because claims are logged and passed between nodes.
const TokenHeader = "bza"

const tokenLabel = "bezhands/access-token-payload/v1\n"

// SignPayload signs the encoded payload segment exactly as it is transmitted.
func SignPayload(key ed25519.PrivateKey, segment string) (string, error) {
	if len(key) != ed25519.PrivateKeySize || segment == "" {
		return "", ErrInvalid
	}
	return base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(tokenLabel+segment))), nil
}

func VerifyPayload(key ed25519.PublicKey, segment, signature string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(signature)
	return err == nil && len(raw) == ed25519.SignatureSize && len(key) == ed25519.PublicKeySize &&
		ed25519.Verify(key, []byte(tokenLabel+segment), raw)
}
