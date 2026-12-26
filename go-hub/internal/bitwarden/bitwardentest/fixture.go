package bitwardentest

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/megamen32/gptadmin/go-hub/internal/bitwarden"
)

// This file builds fake Bitwarden accounts for the black-box tests. It holds
// its own copy of the encryption formats so the tests do not reuse the code
// under test. Every value here is a made-up test value.

const (
	FakeOrgID          = "11111111-2222-4333-8444-555555555555"
	FakeDeviceID       = "00000000-0000-4000-8000-000000000001"
	FakeModified       = "2026-12-01T10:00:00.000Z"
	FakeRevision int64 = 1798243200000
)

// keyRef is a key the fixture can encrypt with: AES pair, or XChaCha key.
type keyRef struct {
	cose bool
	enc  []byte // 32 bytes (AES key or XChaCha key)
	mac  []byte // 32 bytes, AES only
	kid  []byte // 16 bytes, XChaCha only
}

// Account is one fake Bitwarden Account and its sync data.
type Account struct {
	Name, Email, Password  string
	ClientID, ClientSecret string
	profile                map[string]any
	userDecryption         map[string]any // top level of the sync body, as the live server sends it
	ciphers                []map[string]any
	userRef                keyRef
	orgRef                 keyRef
	itemRef                map[string]keyRef // cipher id -> item key, if it has its own key
}

type Config struct {
	Name, Email, Password  string
	ClientID, ClientSecret string
	COSE                   bool
	KDF                    bitwarden.Kdf
}

func Check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// padPKCS7 pads to a multiple of block, with a full block when already aligned.
func padPKCS7(b []byte, block int) []byte {
	n := block - len(b)%block
	return append(append([]byte{}, b...), bytes.Repeat([]byte{byte(n)}, n)...)
}

// padMin pads so the result is at least min bytes long (at least one byte of padding).
func padMin(b []byte, min int) []byte {
	n := min - len(b)
	if n < 1 {
		n = 1
	}
	return append(append([]byte{}, b...), bytes.Repeat([]byte{byte(n)}, n)...)
}

func cborHead(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)}
	case n < 256:
		return []byte{major<<5 | 24, byte(n)}
	case n < 65536:
		return []byte{major<<5 | 25, byte(n >> 8), byte(n)}
	default:
		return []byte{major<<5 | 26, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
	}
}

func CborInt(v int64) []byte {
	if v >= 0 {
		return cborHead(0, uint64(v))
	}
	return cborHead(1, uint64(-1-v))
}

func cborBytes(b []byte) []byte { return append(cborHead(2, uint64(len(b))), b...) }

func cborText(s string) []byte { return append(cborHead(3, uint64(len(s))), s...) }

func cborArray(items ...[]byte) []byte { return cborJoin(4, items) }

func cborMap(kv ...[]byte) []byte { return cborJoin(5, kv) }

func cborJoin(major byte, items [][]byte) []byte {
	n := uint64(len(items))
	if major == 5 {
		n /= 2
	}
	out := cborHead(major, n)
	for _, it := range items {
		out = append(out, it...)
	}
	return out
}

// coseKey encodes a symmetric XChaCha20 COSE_Key.
func coseKey(key, kid []byte) []byte {
	return cborMap(CborInt(1), CborInt(4), CborInt(2), cborBytes(kid),
		CborInt(3), CborInt(-70000),
		CborInt(4), cborArray(CborInt(4), CborInt(3), CborInt(5), CborInt(6)), // key_ops, as the clients write them
		CborInt(-1), cborBytes(key))
}

// encAES makes a type 2 EncString: AES-256-CBC, then HMAC-SHA256 over iv and data.
func encAES(t *testing.T, enc, mac, plain []byte) string {
	t.Helper()
	iv := randBytes(t, 16)
	block, err := aes.NewCipher(enc)
	Check(t, err)
	padded := padPKCS7(plain, 16)
	data := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(data, padded)
	h := hmac.New(sha256.New, mac)
	h.Write(iv)
	h.Write(data)
	return fmt.Sprintf("2.%s|%s|%s", B64(iv), B64(data), B64(h.Sum(nil)))
}

// encCOSE makes a type 7 EncString: XChaCha20-Poly1305 in a COSE_Encrypt0.
// A padded text plaintext gets the 32-byte block padding and text content type.
func encCOSE(t *testing.T, ref keyRef, plain []byte, padded bool) string {
	t.Helper()
	var ct []byte
	body := plain
	if padded {
		body = padPKCS7(plain, 32)
		ct = cborText("application/x.bitwarden.utf8-padded")
	} else {
		ct = CborInt(42)
	}
	prot := cborMap(CborInt(1), CborInt(-70000), CborInt(3), ct, CborInt(4), cborBytes(ref.kid))
	nonce := randBytes(t, 24)
	aead, err := chacha20poly1305.NewX(ref.enc)
	Check(t, err)
	aad := cborArray(cborText("Encrypt0"), cborBytes(prot), cborBytes(nil))
	sealed := aead.Seal(nil, nonce, body, aad)
	msg := cborArray(cborBytes(prot), cborMap(CborInt(5), cborBytes(nonce)), cborBytes(sealed))
	return "7." + B64(msg)
}

// field encrypts one string with a key reference, in the format of the key.
func Field(t *testing.T, ref keyRef, plain string) string {
	t.Helper()
	if ref.cose {
		return encCOSE(t, ref, []byte(plain), true)
	}
	return encAES(t, ref.enc, ref.mac, []byte(plain))
}

func B64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// stretch is the HKDF-Expand step of the master key, written out for the fixture.
func stretch(t *testing.T, master []byte) ([]byte, []byte) {
	t.Helper()
	enc, err := hkdf.Expand(sha256.New, master, "enc", 32)
	Check(t, err)
	mac, err := hkdf.Expand(sha256.New, master, "mac", 32)
	Check(t, err)
	return enc, mac
}

func Build(t *testing.T, cfg Config) *Account {
	t.Helper()
	salt := cfg.Email
	if cfg.COSE {
		salt = "salt-from-the-server" // a new Account has its own salt
	}
	master, err := bitwarden.MasterKey(cfg.Password, salt, cfg.KDF)
	Check(t, err)
	stretchEnc, stretchMac := stretch(t, master)

	acc := &Account{
		Name: cfg.Name, Email: cfg.Email, Password: cfg.Password,
		ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret,
		itemRef: map[string]keyRef{},
	}

	// The user key: 64 bytes (legacy) or a padded COSE key (new format).
	var userRaw []byte
	if cfg.COSE {
		key, kid := randBytes(t, 32), randBytes(t, 16)
		userRaw = padMin(coseKey(key, kid), 65)
		acc.userRef = keyRef{cose: true, enc: key, kid: kid}
	} else {
		userRaw = randBytes(t, 64)
		acc.userRef = keyRef{enc: userRaw[:32], mac: userRaw[32:]}
	}
	userEnc := encAES(t, stretchEnc, stretchMac, userRaw)

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	Check(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	Check(t, err)
	privEnc := encAES(t, acc.userRef.enc, acc.userRef.mac, der)
	if cfg.COSE {
		privEnc = encCOSE(t, acc.userRef, der, false)
	}

	orgRaw := randBytes(t, 64)
	acc.orgRef = keyRef{enc: orgRaw[:32], mac: orgRaw[32:]}
	orgWrapped, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, &priv.PublicKey, orgRaw, nil)
	Check(t, err)

	acc.profile = map[string]any{
		"id":         "user-" + cfg.ClientID,
		"email":      cfg.Email,
		"privateKey": privEnc,
		"organizations": []map[string]any{
			{"id": FakeOrgID, "key": "4." + B64(orgWrapped)},
		},
	}
	kdf := map[string]any{
		"kdfType":        int(cfg.KDF.Type),
		"kdfIterations":  cfg.KDF.Iterations,
		"kdfMemory":      cfg.KDF.Memory,
		"kdfParallelism": cfg.KDF.Parallelism,
	}
	if cfg.COSE {
		acc.profile["key"] = nil
		acc.userDecryption = map[string]any{
			"masterPasswordUnlock": map[string]any{
				"kdf":                       map[string]any{"kdfType": int(cfg.KDF.Type), "iterations": cfg.KDF.Iterations, "memory": cfg.KDF.Memory, "parallelism": cfg.KDF.Parallelism},
				"salt":                      salt,
				"masterKeyEncryptedUserKey": userEnc,
			},
		}
	} else {
		acc.profile["key"] = userEnc
		for k, v := range kdf {
			acc.profile[k] = v
		}
	}

	acc.addCiphers(t)
	return acc
}

// addCiphers adds one item of each kind the sync must handle.
func (a *Account) addCiphers(t *testing.T) {
	t.Helper()
	org := a.orgRef

	// Item with its own key, wrapped by the organisation key.
	var itemRef keyRef
	var wrapped string
	if a.userRef.cose {
		key, kid := randBytes(t, 32), randBytes(t, 16)
		itemRef = keyRef{cose: true, enc: key, kid: kid}
		wrapped = encAES(t, org.enc, org.mac, padMin(coseKey(key, kid), 65))
	} else {
		raw := randBytes(t, 64)
		itemRef = keyRef{enc: raw[:32], mac: raw[32:]}
		wrapped = encAES(t, org.enc, org.mac, raw)
	}
	a.itemRef["c-own"] = itemRef

	login := func(ref keyRef, user, pass string, uris []map[string]any) map[string]any {
		l := map[string]any{"uris": uris, "totp": nil, "passwordRevisionDate": FakeModified}
		if user != "" {
			l["username"] = Field(t, ref, user)
		} else {
			l["username"] = nil
		}
		if pass != "" {
			l["password"] = Field(t, ref, pass)
		} else {
			l["password"] = nil
		}
		return l
	}
	cipher := func(id string, typ int, orgID any, key any, ref keyRef, name string, lg map[string]any, deleted any) map[string]any {
		c := map[string]any{
			"id": id, "type": typ, "organizationId": orgID, "key": key,
			"revisionDate": FakeModified, "deletedDate": deleted, "login": lg, "secureNote": nil,
		}
		if name != "" {
			c["name"] = Field(t, ref, name)
		} else {
			c["name"] = nil
		}
		return c
	}
	uri := func(ref keyRef, u string, match any) map[string]any {
		return map[string]any{"uri": Field(t, ref, u), "match": match}
	}

	shared := cipher("c-shared", 1, FakeOrgID, nil, org, "Shared Mail",
		login(org, "agent-user", "shared-old-pass", []map[string]any{
			uri(org, "https://mail.example.test/login", nil),
			uri(org, "androidapp://com.example.app", nil),
			uri(org, "https://regex.example.test/.*", 4),
		}), nil)
	own := cipher("c-own", 1, FakeOrgID, wrapped, itemRef, "Own Key Login",
		login(itemRef, "own-user", "own-old-pass", []map[string]any{
			uri(itemRef, "https://own.example.test", 1),
		}), nil)
	nopass := cipher("c-nopass", 1, FakeOrgID, nil, org, "No Password",
		login(org, "someone", "", []map[string]any{}), nil)
	deleted := cipher("c-deleted", 1, FakeOrgID, nil, org, "Deleted Login",
		login(org, "gone", "deleted-pass", []map[string]any{}), "2026-12-02T00:00:00.000Z")
	note := cipher("c-note", 2, FakeOrgID, nil, org, "A Note", nil, nil)
	personal := cipher("c-personal", 1, nil, nil, a.userRef, "Personal Login",
		login(a.userRef, "me", "personal-pass", []map[string]any{}), nil)
	broken := cipher("c-broken", 1, FakeOrgID, nil, org, "", login(org, "x", "broken-pass", []map[string]any{}), nil)
	broken["name"] = "2.!!!|broken"

	a.ciphers = []map[string]any{shared, own, nopass, deleted, note, personal, broken}
	for _, c := range a.ciphers {
		storeLogin(c)
	}
}

func (a *Account) cipher(id string) map[string]any {
	for _, c := range a.ciphers {
		if c["id"] == id {
			return c
		}
	}
	return nil
}

// setCipher replaces a cipher by id, as a PUT does.
func (a *Account) setCipher(id string, c map[string]any) bool {
	for i, old := range a.ciphers {
		if old["id"] == id {
			a.ciphers[i] = c
			return true
		}
	}
	return false
}

// Cipher returns one cipher as the server holds it, or nil.
func (a *Account) Cipher(id string) map[string]any { return a.cipher(id) }

// Put replaces the cipher with this id, or adds it. Callers bump the revision.
func (a *Account) Put(id string, c map[string]any) {
	storeLogin(c)
	if !a.setCipher(id, c) {
		a.ciphers = append(a.ciphers, c)
	}
}

// Remove deletes the cipher with this id.
func (a *Account) Remove(id string) {
	kept := a.ciphers[:0]
	for _, c := range a.ciphers {
		if c["id"] != id {
			kept = append(kept, c)
		}
	}
	a.ciphers = kept
}

// SharedLogin builds a login of the shared organisation with a plain name,
// password and host. Its username is "agent-<id>".
func (a *Account) SharedLogin(t *testing.T, id, name, password, host string) map[string]any {
	t.Helper()
	org := a.orgRef
	login := map[string]any{
		"username": Field(t, org, "agent-"+id), "password": Field(t, org, password),
		"uris": []map[string]any{{"uri": Field(t, org, "https://"+host), "match": nil}},
		"totp": nil, "passwordRevisionDate": FakeModified,
	}
	return map[string]any{
		"id": id, "type": 1, "organizationId": FakeOrgID, "key": nil,
		"revisionDate": FakeModified, "deletedDate": nil, "secureNote": nil,
		"name": Field(t, org, name), "login": login,
	}
}

// Accounts returns the two fake accounts: one with the old key format and one
// with the new format and a different KDF.
func Accounts(t *testing.T) []*Account {
	t.Helper()
	legacy := Build(t, Config{
		Name: "legacy", Email: "legacy@example.test", Password: "example-legacy-pass",
		ClientID: "organization.legacy", ClientSecret: "legacy-secret-value",
		KDF: bitwarden.Kdf{Type: bitwarden.KdfPBKDF2, Iterations: 5000},
	})
	cose := Build(t, Config{
		Name: "cose", Email: "cose@example.test", Password: "example-cose-pass",
		ClientID: "organization.cose", ClientSecret: "cose-secret-value", COSE: true,
		KDF: bitwarden.Kdf{Type: bitwarden.KdfArgon2id, Iterations: 2, Memory: 16, Parallelism: 1},
	})
	return []*Account{legacy, cose}
}
