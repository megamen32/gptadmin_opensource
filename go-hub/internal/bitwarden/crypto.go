package bitwarden

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Bitwarden account crypto, as used for the sync: the master key from the
// password, the user key, the private key and organisation keys, and the
// encrypted strings ("2.", "4.", "7."). Every function here is pure: the only
// input that comes from outside is the random source passed in explicitly.

// Limits on KDF parameters. The lower bounds are Bitwarden's own minimums, so a
// weaker account is refused. The upper bounds keep a bad server response from
// asking for unbounded work or memory.
const (
	pbkdf2MinIterations  = 5000
	pbkdf2MaxIterations  = 2_000_000
	argon2MinIterations  = 2
	argon2MaxIterations  = 10
	argon2MinMemoryMiB   = 16
	argon2MaxMemoryMiB   = 128 // the whole hub has a 1 GiB budget
	argon2MinParallelism = 1
	argon2MaxParallelism = 16
	maxEncStringLen      = 1 << 20
	keyLen               = 32
	legacyKeyLen         = 64
	aesBlock             = 16
	hashLen              = 32
)

var (
	errKdfParams      = errors.New("bitwarden: KDF parameters are outside the allowed range")
	errEmptyInput     = errors.New("bitwarden: empty input")
	errEncString      = errors.New("bitwarden: malformed encrypted string")
	errEncType        = errors.New("bitwarden: unsupported encrypted string type")
	errKeyType        = errors.New("bitwarden: the key does not match the encrypted string")
	errDecrypt        = errors.New("bitwarden: cannot decrypt")
	errKeyFormat      = errors.New("bitwarden: malformed key")
	errKeyLength      = errors.New("bitwarden: key has an unsupported length")
	errPadding        = errors.New("bitwarden: invalid padding")
	errPrivateKey     = errors.New("bitwarden: private key is not an RSA PKCS8 key")
	errRandom         = errors.New("bitwarden: random source failed")
	errNotRSAEncoding = errors.New("bitwarden: not an RSA encrypted string")
)

// KdfType is the key derivation function of an account.
type KdfType int

const (
	KdfPBKDF2   KdfType = 0
	KdfArgon2id KdfType = 1
)

// Kdf holds the derivation parameters. Memory is in MiB and is used for Argon2id only.
type Kdf struct {
	Type        KdfType
	Iterations  int
	Memory      int
	Parallelism int
}

// Key is a symmetric key: a legacy AES-256-CBC and HMAC-SHA256 pair, or a COSE
// key (XChaCha20-Poly1305 or XAES-256-GCM) with its key id. The key bytes are never printed.
type Key struct {
	kind keyKind
	alg  int64 // COSE algorithm, COSE keys only
	enc  []byte
	mac  []byte
	kid  []byte
}

type keyKind int

const (
	keyAES keyKind = iota + 1
	keyCOSE
)

// String hides the key material.
func (Key) String() string { return "bitwarden.Key(redacted)" }

// GoString hides the key material.
func (Key) GoString() string { return "bitwarden.Key(redacted)" }

// validateKdf checks the parameters against the bounds above.
func validateKdf(kdf Kdf) error {
	switch kdf.Type {
	case KdfPBKDF2:
		if kdf.Iterations < pbkdf2MinIterations || kdf.Iterations > pbkdf2MaxIterations {
			return errKdfParams
		}
	case KdfArgon2id:
		if kdf.Iterations < argon2MinIterations || kdf.Iterations > argon2MaxIterations ||
			kdf.Memory < argon2MinMemoryMiB || kdf.Memory > argon2MaxMemoryMiB ||
			kdf.Parallelism < argon2MinParallelism || kdf.Parallelism > argon2MaxParallelism {
			return errKdfParams
		}
	default:
		return errKdfParams
	}
	return nil
}

// MasterKey derives the 32-byte master key. The salt is the email in lower case
// without surrounding spaces (PBKDF2) or its SHA-256 (Argon2id).
func MasterKey(password, email string, kdf Kdf) ([]byte, error) {
	if err := validateKdf(kdf); err != nil {
		return nil, err
	}
	if password == "" || strings.TrimSpace(email) == "" {
		return nil, errEmptyInput
	}
	salt := []byte(strings.ToLower(strings.TrimSpace(email)))
	if kdf.Type == KdfPBKDF2 {
		return pbkdf2.Key(sha256.New, password, salt, kdf.Iterations, hashLen)
	}
	digest := sha256.Sum256(salt)
	return argon2.IDKey([]byte(password), digest[:], uint32(kdf.Iterations),
		uint32(kdf.Memory)*1024, uint8(kdf.Parallelism), hashLen), nil
}

// StretchMasterKey expands the master key into the AES and MAC keys that
// unwrap the user key ("enc" and "mac" are the HKDF-Expand info strings).
func StretchMasterKey(master []byte) (Key, error) {
	if len(master) != hashLen {
		return Key{}, errKeyLength
	}
	enc, err := hkdf.Expand(sha256.New, master, "enc", keyLen)
	if err != nil {
		return Key{}, errKeyFormat
	}
	mac, err := hkdf.Expand(sha256.New, master, "mac", keyLen)
	if err != nil {
		return Key{}, errKeyFormat
	}
	return Key{kind: keyAES, enc: enc, mac: mac}, nil
}

// ParseKey reads a key from its bytes: 64 bytes is a legacy AES key pair; a
// longer value is a padded COSE_Key.
func ParseKey(raw []byte) (Key, error) {
	switch {
	case len(raw) == legacyKeyLen:
		return Key{
			kind: keyAES,
			enc:  append([]byte{}, raw[:keyLen]...),
			mac:  append([]byte{}, raw[keyLen:]...),
		}, nil
	case len(raw) > legacyKeyLen:
		body, err := unpadLast(raw)
		if err != nil {
			return Key{}, errKeyFormat
		}
		return parseCOSEKey(body)
	default:
		return Key{}, errKeyLength
	}
}

// parseEncString splits "2.iv|data|mac", "7.data" or "4.data" into its parts,
// checking each length before any decryption.
type encString struct {
	typ  string
	iv   []byte
	data []byte
	mac  []byte
}

func parseEncString(s string) (encString, error) {
	if s == "" {
		return encString{}, errEmptyInput
	}
	if len(s) > maxEncStringLen {
		return encString{}, errEncString
	}
	typ, rest, ok := strings.Cut(s, ".")
	if !ok {
		return encString{}, errEncString
	}
	parts := strings.Split(rest, "|")
	switch typ {
	case "2":
		if len(parts) != 3 {
			return encString{}, errEncString
		}
		iv, err1 := decodeB64(parts[0])
		data, err2 := decodeB64(parts[1])
		mac, err3 := decodeB64(parts[2])
		if err1 != nil || err2 != nil || err3 != nil ||
			len(iv) != aesBlock || len(data) == 0 || len(data)%aesBlock != 0 || len(mac) != hashLen {
			return encString{}, errEncString
		}
		return encString{typ: typ, iv: iv, data: data, mac: mac}, nil
	case "4", "7":
		if len(parts) != 1 {
			return encString{}, errEncString
		}
		data, err := decodeB64(parts[0])
		if err != nil || len(data) == 0 {
			return encString{}, errEncString
		}
		return encString{typ: typ, data: data}, nil
	default:
		return encString{}, errEncType
	}
}

func decodeB64(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}

// Decrypt opens a "2." (with a legacy key) or a "7." (with a COSE key)
// string. The MAC of "2." is checked in constant time before any decryption.
func Decrypt(key Key, enc string) ([]byte, error) {
	parsed, err := parseEncString(enc)
	if err != nil {
		return nil, err
	}
	switch parsed.typ {
	case "2":
		if key.kind != keyAES {
			return nil, errKeyType
		}
		return openCBCHMAC(key, parsed)
	case "7":
		if key.kind != keyCOSE {
			return nil, errKeyType
		}
		return openCOSE(key, parsed.data)
	default:
		return nil, errEncType
	}
}

func openCBCHMAC(key Key, p encString) ([]byte, error) {
	h := hmac.New(sha256.New, key.mac)
	h.Write(p.iv)
	h.Write(p.data)
	if !hmac.Equal(h.Sum(nil), p.mac) {
		return nil, errDecrypt
	}
	block, err := aes.NewCipher(key.enc)
	if err != nil {
		return nil, errKeyFormat
	}
	plain := make([]byte, len(p.data))
	cipher.NewCBCDecrypter(block, p.iv).CryptBlocks(plain, p.data)
	return unpadPKCS7(plain, aesBlock)
}

// Encrypt makes a "2." string with a legacy key, or a "7." string with a
// COSE key. The IV or nonce is read from rand.
func Encrypt(key Key, plaintext []byte, rand io.Reader) (string, error) {
	switch key.kind {
	case keyAES:
		iv := make([]byte, aesBlock)
		if _, err := io.ReadFull(rand, iv); err != nil {
			return "", errRandom
		}
		block, err := aes.NewCipher(key.enc)
		if err != nil {
			return "", errKeyFormat
		}
		padded := padPKCS7(plaintext, aesBlock)
		data := make([]byte, len(padded))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(data, padded)
		h := hmac.New(sha256.New, key.mac)
		h.Write(iv)
		h.Write(data)
		return "2." + base64.StdEncoding.EncodeToString(iv) + "|" +
			base64.StdEncoding.EncodeToString(data) + "|" +
			base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
	case keyCOSE:
		return sealCOSE(key, plaintext, true, rand)
	default:
		return "", errKeyType
	}
}

// DecryptPrivateKey opens the account's private key ("2." or "7.") with the
// user key and parses the PKCS8 RSA key inside.
func DecryptPrivateKey(userKey Key, enc string) (*rsa.PrivateKey, error) {
	der, err := Decrypt(userKey, enc)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, errPrivateKey
	}
	priv, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errPrivateKey
	}
	return priv, nil
}

// DecryptRSA opens a "4." string (RSA-OAEP with SHA-1), such as an
// organisation key.
func DecryptRSA(priv *rsa.PrivateKey, enc string) ([]byte, error) {
	if priv == nil {
		return nil, errPrivateKey
	}
	parsed, err := parseEncString(enc)
	if err != nil {
		return nil, err
	}
	if parsed.typ != "4" {
		return nil, errNotRSAEncoding
	}
	out, err := rsa.DecryptOAEP(sha1.New(), nil, priv, parsed.data, nil)
	if err != nil {
		return nil, errDecrypt
	}
	return out, nil
}

// ValueHash is HMAC-SHA256 of a secret value, base64 encoded. The key is
// kept by the hub, so a stored hash does not reveal the value.
func ValueHash(key []byte, value string) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(value))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// padPKCS7 pads to a multiple of block; an aligned input gets a full block.
func padPKCS7(b []byte, block int) []byte {
	n := block - len(b)%block
	out := make([]byte, 0, len(b)+n)
	out = append(out, b...)
	for i := 0; i < n; i++ {
		out = append(out, byte(n))
	}
	return out
}

// unpadPKCS7 removes PKCS#7 padding after checking every pad byte.
func unpadPKCS7(b []byte, block int) ([]byte, error) {
	if len(b) == 0 || len(b)%block != 0 {
		return nil, errPadding
	}
	n := int(b[len(b)-1])
	if n == 0 || n > block || n > len(b) {
		return nil, errPadding
	}
	for _, c := range b[len(b)-n:] {
		if int(c) != n {
			return nil, errPadding
		}
	}
	return b[:len(b)-n], nil
}

// unpadLast removes the padding of keys and COSE texts: the last byte gives
// the number of pad bytes, which must be between 1 and the length.
func unpadLast(b []byte) ([]byte, error) {
	if len(b) == 0 {
		return nil, errPadding
	}
	n := int(b[len(b)-1])
	if n == 0 || n > len(b) {
		return nil, errPadding
	}
	return b[:len(b)-n], nil
}
