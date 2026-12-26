package bitwarden

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// Vectors of the specification, c2sp.org/XAES-256-GCM. The two keys cover both
// values of the top bit in the subkey derivation.
func TestXAES256GCMVectors(t *testing.T) {
	for _, tt := range []struct {
		key  byte
		aad  string
		want string
	}{
		{1, "", "ce546ef63c9cc60765923609b33a9a1974e96e52daf2fcf7075e2271"},
		{3, "c2sp.org/XAES-256-GCM", "986ec1832593df5443a179437fd083bf3fdb41abd740a21f71eb769d"},
	} {
		aead, err := newXAES256GCM(bytes.Repeat([]byte{tt.key}, 32))
		if err != nil {
			t.Fatal(err)
		}
		nonce := []byte("ABCDEFGHIJKLMNOPQRSTUVWX")
		sealed := aead.Seal(nil, nonce, []byte("XAES-256-GCM"), []byte(tt.aad))
		if got := hex.EncodeToString(sealed); got != tt.want {
			t.Errorf("key %d: sealed = %s, want %s", tt.key, got, tt.want)
		}
		plain, err := aead.Open(nil, nonce, sealed, []byte(tt.aad))
		if err != nil || string(plain) != "XAES-256-GCM" {
			t.Errorf("key %d: open = %q, %v", tt.key, plain, err)
		}
		sealed[0] ^= 1
		if _, err := aead.Open(nil, nonce, sealed, []byte(tt.aad)); err == nil {
			t.Errorf("key %d: a changed message was accepted", tt.key)
		}
	}
	if _, err := newXAES256GCM(make([]byte, 16)); err == nil {
		t.Error("a short key was accepted")
	}
}

func TestCOSEKeyAndMessageUseTheSameAlgorithm(t *testing.T) {
	keys := map[int64]Key{}
	for _, alg := range []int64{coseAlgXChaCha, coseAlgXAES} {
		raw := encodeCBOR(cborMapItem(pair(1, cborInt(4)), pair(2, cborBytesItem(seq(0, 16))), pair(3, cborInt(alg)), pair(-1, cborBytesItem(seq(0, 32)))))
		key, err := parseCOSEKey(raw)
		if err != nil {
			t.Fatal(err)
		}
		keys[alg] = key
	}
	for alg, key := range keys {
		sealed, err := Encrypt(key, []byte("text"), bytes.NewReader(seq(0, 24)))
		if err != nil {
			t.Fatal(err)
		}
		for other, k := range keys {
			plain, err := Decrypt(k, sealed)
			if (err == nil) != (alg == other) || err == nil && string(plain) != "text" {
				t.Errorf("sealed with %d, opened with %d: %q, %v", alg, other, plain, err)
			}
		}
	}
}
