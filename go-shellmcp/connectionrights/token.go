package connectionrights

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"maps"
)

// TokenClaim lets a node without the token secret verify who issued an access
// token. Older nodes ignore it and keep checking the ordinary token signature.
// The claim is as sensitive as the token: strip it before logging claims.
const TokenClaim = "bza"

const tokenLabel = "bezhands/access-token-claims/v1\n"

func tokenBytes(claims map[string]any) ([]byte, error) {
	unsigned := maps.Clone(claims)
	delete(unsigned, TokenClaim)
	raw, err := json.Marshal(unsigned)
	return append([]byte(tokenLabel), raw...), err
}

func SignClaims(key ed25519.PrivateKey, claims map[string]any) (string, error) {
	raw, err := tokenBytes(claims)
	if err != nil || len(key) != ed25519.PrivateKeySize {
		return "", ErrInvalid
	}
	return base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, raw)), nil
}

// VerifyClaims expects claims decoded with json.Number, so that every number
// keeps the exact text that was signed.
func VerifyClaims(key ed25519.PublicKey, claims map[string]any) bool {
	text, _ := claims[TokenClaim].(string)
	signature, err := base64.RawURLEncoding.Strict().DecodeString(text)
	if err != nil || len(signature) != ed25519.SignatureSize || len(key) != ed25519.PublicKeySize {
		return false
	}
	raw, err := tokenBytes(claims)
	return err == nil && ed25519.Verify(key, raw, signature)
}
