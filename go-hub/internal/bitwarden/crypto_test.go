package bitwarden

import (
	"bytes"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func TestMasterKeyVectors(t *testing.T) {
	tests := []struct {
		name string
		kdf  Kdf
		want []byte
	}{
		{"pbkdf2", Kdf{Type: KdfPBKDF2, Iterations: 10000}, pbkdf2MasterVector},
		{"argon2id", Kdf{Type: KdfArgon2id, Iterations: 4, Memory: 32, Parallelism: 2}, argon2MasterVector},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := MasterKey("67t9b5g67$%Dh89n", "test_key", tt.kdf)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tt.want) {
				t.Errorf("master key = %x, want %x", got, tt.want)
			}
		})
	}
}

func TestMasterKeyEmailIsNormalised(t *testing.T) {
	kdf := Kdf{Type: KdfPBKDF2, Iterations: 5000}
	a, err := MasterKey("pw", "User@Example.test", kdf)
	if err != nil {
		t.Fatal(err)
	}
	b, err := MasterKey("pw", "  user@example.test ", kdf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Error("the email is not trimmed and lower-cased before the derivation")
	}
}

func TestMasterKeyRejectsBadInput(t *testing.T) {
	tests := []struct {
		name     string
		password string
		email    string
		kdf      Kdf
		wantErr  error
	}{
		{"pbkdf2 below minimum", "pw", "a@b.test", Kdf{Type: KdfPBKDF2, Iterations: 4999}, errKdfParams},
		{"pbkdf2 above maximum", "pw", "a@b.test", Kdf{Type: KdfPBKDF2, Iterations: 2_000_001}, errKdfParams},
		{"argon2 one pass", "pw", "a@b.test", Kdf{Type: KdfArgon2id, Iterations: 1, Memory: 16, Parallelism: 1}, errKdfParams},
		{"argon2 memory below 16 MiB", "pw", "a@b.test", Kdf{Type: KdfArgon2id, Iterations: 2, Memory: 15, Parallelism: 1}, errKdfParams},
		{"argon2 memory above the limit", "pw", "a@b.test", Kdf{Type: KdfArgon2id, Iterations: 2, Memory: 129, Parallelism: 1}, errKdfParams},
		{"argon2 zero lanes", "pw", "a@b.test", Kdf{Type: KdfArgon2id, Iterations: 2, Memory: 16, Parallelism: 0}, errKdfParams},
		{"unknown kdf", "pw", "a@b.test", Kdf{Type: KdfType(7), Iterations: 5000}, errKdfParams},
		{"empty password", "", "a@b.test", Kdf{Type: KdfPBKDF2, Iterations: 5000}, errEmptyInput},
		{"blank email", "pw", "   ", Kdf{Type: KdfPBKDF2, Iterations: 5000}, errEmptyInput},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := MasterKey(tt.password, tt.email, tt.kdf); !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestStretchVector(t *testing.T) {
	k, err := StretchMasterKey(stretchInputVector)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(k.enc, stretchEncVector) || !bytes.Equal(k.mac, stretchMacVector) {
		t.Errorf("stretched enc=%x mac=%x", k.enc, k.mac)
	}
	if _, err := StretchMasterKey(make([]byte, 31)); !errors.Is(err, errKeyLength) {
		t.Errorf("short master key: err = %v", err)
	}
}

func TestParseEncStringTable(t *testing.T) {
	iv := base64.StdEncoding.EncodeToString(make([]byte, 16))
	data := base64.StdEncoding.EncodeToString(make([]byte, 16))
	mac := base64.StdEncoding.EncodeToString(make([]byte, 32))
	tests := []struct {
		name    string
		in      string
		wantErr error
	}{
		{"valid type 2", "2." + iv + "|" + data + "|" + mac, nil},
		{"valid type 7", "7." + base64.StdEncoding.EncodeToString([]byte{1, 2, 3}), nil},
		{"empty", "", errEmptyInput},
		{"no dot", "2" + iv, errEncString},
		{"too long", "7." + strings.Repeat("A", maxEncStringLen), errEncString},
		{"unknown type", "9.AAAA", errEncType},
		{"type 2 with two parts", "2." + iv + "|" + data, errEncString},
		{"type 2 short iv", "2." + "AAAA" + "|" + data + "|" + mac, errEncString},
		{"type 2 empty data", "2." + iv + "||" + mac, errEncString},
		{"type 2 data not block aligned", "2." + iv + "|" + base64.StdEncoding.EncodeToString(make([]byte, 5)) + "|" + mac, errEncString},
		{"type 2 short mac", "2." + iv + "|" + data + "|" + base64.StdEncoding.EncodeToString(make([]byte, 16)), errEncString},
		{"bad base64", "2.!!!|" + data + "|" + mac, errEncString},
		{"type 7 empty", "7.", errEncString},
		{"type 7 two parts", "7.AAAA|AAAA", errEncString},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseEncString(tt.in)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestDecryptVectors(t *testing.T) {
	cbcKey := Key{kind: keyAES, enc: cbcKeyVector[:32], mac: cbcKeyVector[32:]}
	cbcString := "2." + b64(cbcIVVector) + "|" + b64(cbcDataVector) + "|" + b64(cbcMacVector)
	cose := Key{kind: keyCOSE, alg: coseAlgXChaCha, enc: seq(0, 32), kid: seq(0, 16)}
	tests := []struct {
		name string
		key  Key
		enc  string
		want string
	}{
		{"type 2 SDK vector", cbcKey, cbcString, "Bitwarden SDK test vector"},
		{"type 7 SDK vector", cose, "7." + b64(coseMessageVector), "Message test vector"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Decrypt(tt.key, tt.enc)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("plaintext = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDecryptRejects(t *testing.T) {
	cbcKey := Key{kind: keyAES, enc: cbcKeyVector[:32], mac: cbcKeyVector[32:]}
	cose := Key{kind: keyCOSE, alg: coseAlgXChaCha, enc: seq(0, 32), kid: seq(0, 16)}
	badMac := "2." + b64(cbcIVVector) + "|" + b64(cbcDataVector) + "|" + b64(flipFirst(cbcMacVector))
	goodCBC := "2." + b64(cbcIVVector) + "|" + b64(cbcDataVector) + "|" + b64(cbcMacVector)
	wrongKid := Key{kind: keyCOSE, alg: coseAlgXChaCha, enc: seq(0, 32), kid: seq(1, 17)}
	wrongAlgorithm := Key{kind: keyCOSE, alg: coseAlgXChaCha, enc: seq(0, 32)}
	tests := []struct {
		name    string
		key     Key
		enc     string
		wantErr error
	}{
		{"tampered MAC", cbcKey, badMac, errDecrypt},
		{"legacy string with COSE key", cose, goodCBC, errKeyType},
		{"COSE string with legacy key", cbcKey, "7." + b64(coseMessageVector), errKeyType},
		{"COSE string with another key id", wrongKid, "7." + b64(coseMessageVector), errKeyID},
		{"COSE string with a key that has no id", wrongAlgorithm, "7." + b64(coseMessageVector), errKeyID},
		{"type 4 is not a symmetric string", cbcKey, "4." + b64(cbcDataVector), errEncType},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Decrypt(tt.key, tt.enc); !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestEncryptRoundTrip(t *testing.T) {
	legacy := Key{kind: keyAES, enc: seq(0, 32), mac: seq(32, 64)}
	cose := Key{kind: keyCOSE, alg: coseAlgXChaCha, enc: seq(0, 32), kid: seq(0, 16)}
	for _, tt := range []struct {
		name string
		key  Key
		text string
	}{
		{"legacy short", legacy, "pw"},
		{"legacy block aligned", legacy, strings.Repeat("x", 32)},
		{"legacy empty", legacy, ""},
		{"xchacha", cose, "a longer password with spaces 123"},
		{"xchacha exactly 32 bytes", cose, strings.Repeat("y", 32)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			enc, err := Encrypt(tt.key, []byte(tt.text), bytes.NewReader(bytes.Repeat([]byte{0xAA}, 64)))
			if err != nil {
				t.Fatal(err)
			}
			got, err := Decrypt(tt.key, enc)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.text {
				t.Errorf("round trip = %q, want %q", got, tt.text)
			}
		})
	}
}

func TestEncryptRejectsShortRandom(t *testing.T) {
	legacy := Key{kind: keyAES, enc: seq(0, 32), mac: seq(32, 64)}
	cose := Key{kind: keyCOSE, alg: coseAlgXChaCha, enc: seq(0, 32), kid: seq(0, 16)}
	for _, key := range []Key{legacy, cose} {
		if _, err := Encrypt(key, []byte("x"), bytes.NewReader(make([]byte, 4))); !errors.Is(err, errRandom) {
			t.Errorf("short random source: err = %v", err)
		}
	}
	if _, err := Encrypt(Key{}, []byte("x"), bytes.NewReader(nil)); !errors.Is(err, errKeyType) {
		t.Errorf("empty key: err = %v", err)
	}
}

func TestValueHash(t *testing.T) {
	// RFC 4231 style check: HMAC-SHA256("key", "The quick brown fox jumps over the lazy dog").
	want, err := hex.DecodeString("f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		key   []byte
		value string
		want  string
	}{
		{"known HMAC", []byte("key"), "The quick brown fox jumps over the lazy dog", base64.StdEncoding.EncodeToString(want)},
		{"other key differs", []byte("other"), "The quick brown fox jumps over the lazy dog", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ValueHash(tt.key, tt.value)
			if tt.want == "" {
				if got == base64.StdEncoding.EncodeToString(want) {
					t.Error("different keys gave the same hash")
				}
				return
			}
			if got != tt.want {
				t.Errorf("hash = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestDecryptRSATable(t *testing.T) {
	symmetric := "2." + b64(cbcIVVector) + "|" + b64(cbcDataVector) + "|" + b64(cbcMacVector)
	tests := []struct {
		name    string
		priv    *rsa.PrivateKey
		enc     string
		wantErr error
	}{
		{"no private key", nil, "4.AAAA", errPrivateKey},
		{"symmetric string instead of RSA", &rsa.PrivateKey{}, symmetric, errNotRSAEncoding},
		{"empty string", &rsa.PrivateKey{}, "", errEmptyInput},
		{"RSA string that is not base64", &rsa.PrivateKey{}, "4.!!!", errEncString},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := DecryptRSA(tt.priv, tt.enc); !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// seq returns the bytes from, from+1, ... below to.
func seq(from, to byte) []byte {
	out := make([]byte, 0, to-from)
	for i := from; i < to; i++ {
		out = append(out, i)
	}
	return out
}

func flipFirst(b []byte) []byte {
	out := append([]byte{}, b...)
	out[0] ^= 0x01
	return out
}
