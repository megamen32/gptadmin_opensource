package receiptredaction

import (
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/json"
	"errors"
)

// Bound both streams before the inner and outer base64 encodings and leave
// room for the inline receipt within the 64 MiB queue transport ceiling.
const MaxSealedStream = 8 << 20

// SealOutput encrypts the whole result, including early command errors and
// binary output. No vault values or matching service go to the executor.
func SealOutput(key []byte, id string, value any) ([]byte, error) {
	pub, err := ecdh.X25519().NewPublicKey(key)
	if err != nil {
		return nil, err
	}
	pk, err := hpke.NewDHKEMPublicKey(pub)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	// The queue accepts at most 64 MiB including base64 and JSON framing.
	if len(plain) >= (64<<20)*3/4-4096 {
		return nil, errors.New("sealed receipt exceeds transport ceiling")
	}
	return hpke.Seal(pk, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte(id), plain)
}
