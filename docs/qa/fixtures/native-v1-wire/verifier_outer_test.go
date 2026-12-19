package nativev1wire

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestStrictOuterEnvelopePinnedFixture(t *testing.T) {
	data, err := os.ReadFile("public-native-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		ID      string `json:"request_id"`
		Subject string `json:"pinned_subject_hex"`
		Base64  string `json:"original_b64"`
	}
	if err = json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	subject, err := hex.DecodeString(fixture.Subject)
	if err != nil || len(subject) != 32 {
		t.Fatal("invalid fixture subject")
	}
	id, err := hex.DecodeString(fixture.ID)
	if err != nil || len(id) != 16 {
		t.Fatal("invalid fixture id")
	}
	expected := TrustedExpected{Domain: "domain-fixture", Executor: "executor-fixture", Sequence: 9007199254740993, CanonicalArgs: []byte(`{"argv":["printf","%s","v06 <& café\n🌍"]}`)}
	copy(expected.Subject[:], subject)
	copy(expected.ID[:], id)
	outer, err := base64.StdEncoding.DecodeString(fixture.Base64)
	if err != nil {
		t.Fatal(err)
	}
	result, err := VerifyOuterEnvelope(outer, expected)
	if err != nil || result.ID() != expected.ID || result.SubjectKey() != expected.Subject || result.Sequence() != expected.Sequence ||
		!bytes.Equal(result.CanonicalArgs(), expected.CanonicalArgs) || len(result.Argv()) != 3 {
		t.Fatal("public fixture did not verify")
	}
	var fields map[string]string
	if err = json.Unmarshal(outer, &fields); err != nil {
		t.Fatal(err)
	}
	op, sig := fields["operation_b64"], fields["signature_b64"]
	for name, raw := range map[string][]byte{
		"leading whitespace": append([]byte(" "), outer...),
		"trailing JSON":      append(bytes.Clone(outer), []byte("{}")...),
		"oversized":          bytes.Repeat([]byte{0}, 16385),
		"other member":       canonical(map[string]string{"operation_b64": op, "signature_b64": sig, "rights": "not-a-grant"}),
		"duplicate":          []byte(`{"operation_b64":"` + op + `","operation_b64":"` + op + `","signature_b64":"` + sig + `"}`),
		"unpadded signature": canonical(map[string]string{"operation_b64": op, "signature_b64": strings.TrimRight(sig, "=")}),
		"base64 line break":  canonical(map[string]string{"operation_b64": op + "\n", "signature_b64": sig}),
		"short signature":    canonical(map[string]string{"operation_b64": op, "signature_b64": "AA=="}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, e := VerifyOuterEnvelope(raw, expected); e == nil {
				t.Fatal("nonconforming wrapper verified")
			}
		})
	}
	wrong := expected
	wrong.ID[0] ^= 1
	if _, e := VerifyOuterEnvelope(outer, wrong); e == nil {
		t.Fatal("fixture accepted under different stable route operation ID")
	}
	// Proof getters do not expose mutable retained signed fields.
	result.Argv()[0] = "changed"
	result.CanonicalArgs()[0] = 0
	if result.Argv()[0] != "printf" || !bytes.Equal(result.CanonicalArgs(), expected.CanonicalArgs) {
		t.Fatal("proof bytes were mutable")
	}
}
