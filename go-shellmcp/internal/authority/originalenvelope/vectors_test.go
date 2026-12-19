package originalenvelope

import (
	"encoding/hex"
	"testing"

	"github.com/zeebo/blake3"
)

func TestPublishedPrimitiveCompatibilityVectors(t *testing.T) {
	// RFC 8032 §7.1, ordinary positive Ed25519 test vector 1, empty input.
	public, err := hex.DecodeString("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a")
	if err != nil {
		t.Fatal(err)
	}
	sig, err := hex.DecodeString("e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b")
	if err != nil || !verifyEd25519ZIP215(PublicKey(public), nil, sig) {
		t.Fatal("configured verifier rejected published positive Ed25519 vector")
	}
	// BLAKE3-team/BLAKE3 test_vectors.json, input length zero, first 32 bytes.
	hash := blake3.Sum256(nil)
	if hex.EncodeToString(hash[:]) != "af1349b9f5f9a1a6a0404dea36dcc9499bcb25c9adc112b7cc9a93cae41f3262" {
		t.Fatal("configured BLAKE3 dependency rejected published vector")
	}
}

func TestDraftArgumentCodecRejectsAmbiguousRepresentations(t *testing.T) {
	for _, raw := range []string{"[]", "null", "{\"a\":1,\"a\":2}", "{\"z\":1,\"a\":2}", "{ \"a\":2}", "{\"a\":2} {}"} {
		if validCanonicalArgs([]byte(raw)) {
			t.Fatal("ambiguous argument representation was accepted")
		}
	}
	if !validCanonicalArgs([]byte("{\"a\":2,\"z\":1}")) {
		t.Fatal("deterministic Go JSON object not accepted")
	}
}
