package bitwarden

import (
	"bytes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"io"

	"golang.org/x/crypto/chacha20poly1305"
)

// COSE parts of Bitwarden's newer format: a COSE_Encrypt0 message, encrypted with
// XChaCha20-Poly1305 or XAES-256-GCM
// (optionally tagged 16), with the nonce in the unprotected header (label 5),
// and a COSE_Key for symmetric keys.

const (
	coseAlgXChaCha         = -70000
	coseAlgXAES            = -70010
	coseKeyTypeSymmetric   = 4
	coseLabelAlg           = 1
	coseLabelContentType   = 3
	coseLabelKeyID         = 4
	coseLabelNonce         = 5
	coseKeyLabelKty        = 1
	coseKeyLabelKid        = 2
	coseKeyLabelAlg        = 3
	coseKeyLabelValue      = -1
	coseTagEncrypt0        = 16
	xchachaKeyLen          = 32
	keyIDLen               = 16
	xchachaNonceLen        = 24
	contentTypeOctetStream = 42
	contentTypePaddedUTF8  = "application/x.bitwarden.utf8-padded"
	textPadBlock           = 32
)

var (
	errCOSE    = errors.New("bitwarden: malformed COSE message")
	errCOSEAlg = errors.New("bitwarden: unsupported COSE algorithm")
	errKeyID   = errors.New("bitwarden: key id does not match the message")
	errCOSEKey = errors.New("bitwarden: malformed COSE key")
)

// coseMessage is a parsed COSE_Encrypt0 with its protected bytes kept as sent,
// since the authenticated data is built from them.
type coseMessage struct {
	protected []byte
	alg       int64
	kid       []byte
	padded    bool
	nonce     []byte
	body      []byte
}

// parseCOSEEncrypt0 reads a COSE_Encrypt0 and checks its header fields.
func parseCOSEEncrypt0(data []byte) (coseMessage, error) {
	root, err := decodeCBOR(data)
	if err != nil {
		return coseMessage{}, err
	}
	if root.major == cborTag {
		if root.tag != coseTagEncrypt0 {
			return coseMessage{}, errCOSE
		}
		root = root.items[0]
	}
	if root.major != cborArray || len(root.items) != 3 {
		return coseMessage{}, errCOSE
	}
	prot, unprot, body := root.items[0], root.items[1], root.items[2]
	if prot.major != cborBytes || body.major != cborBytes {
		return coseMessage{}, errCOSE
	}
	protMap, err := decodeCBOR(prot.bytes)
	if err != nil {
		return coseMessage{}, err
	}
	header, err := intFields(protMap)
	if err != nil {
		return coseMessage{}, err
	}
	alg, ok := header[coseLabelAlg]
	if !ok || !knownCOSEAlg(alg) {
		return coseMessage{}, errCOSEAlg
	}
	kid, ok := header[coseLabelKeyID]
	if !ok || kid.major != cborBytes || len(kid.bytes) != keyIDLen {
		return coseMessage{}, errCOSE
	}
	msg := coseMessage{protected: prot.bytes, alg: alg.num, kid: kid.bytes, body: body.bytes}
	if ct, ok := header[coseLabelContentType]; ok && ct.major == cborText && ct.text == contentTypePaddedUTF8 {
		msg.padded = true
	}
	unprotHeader, err := intFields(unprot)
	if err != nil {
		return coseMessage{}, err
	}
	nonce, ok := unprotHeader[coseLabelNonce]
	if !ok || nonce.major != cborBytes || len(nonce.bytes) != xchachaNonceLen {
		return coseMessage{}, errCOSE
	}
	msg.nonce = nonce.bytes
	return msg, nil
}

// coseAAD is the Enc_structure of COSE_Encrypt0: ["Encrypt0", protected, h”].
func coseAAD(protected []byte) []byte {
	return encodeCBOR(cborArrayItem(cborTextItem("Encrypt0"), cborBytesItem(protected), cborBytesItem(nil)))
}

// openCOSE authenticates and decrypts a "7." message, then strips the padding
// when the content type says the text is padded.
func openCOSE(key Key, data []byte) ([]byte, error) {
	msg, err := parseCOSEEncrypt0(data)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(msg.kid, key.kid) {
		return nil, errKeyID
	}
	if msg.alg != key.alg {
		return nil, errKeyType
	}
	aead, err := coseCipher(key)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, msg.nonce, msg.body, coseAAD(msg.protected))
	if err != nil {
		return nil, errDecrypt
	}
	if msg.padded {
		return unpadLast(plain)
	}
	return plain, nil
}

// sealCOSE writes a "7." string. Text is padded to 32-byte blocks and labelled
// as padded text, as the Bitwarden clients do.
func sealCOSE(key Key, plaintext []byte, text bool, rand io.Reader) (string, error) {
	if key.kind != keyCOSE {
		return "", errKeyType
	}
	body := plaintext
	content := cborItem{major: cborUint, num: contentTypeOctetStream}
	if text {
		body = padPKCS7(plaintext, textPadBlock)
		content = cborTextItem(contentTypePaddedUTF8)
	}
	protected := encodeCBOR(cborMapItem(
		pair(coseLabelAlg, cborInt(key.alg)),
		pair(coseLabelContentType, content),
		pair(coseLabelKeyID, cborBytesItem(key.kid)),
	))
	nonce := make([]byte, xchachaNonceLen)
	if _, err := io.ReadFull(rand, nonce); err != nil {
		return "", errRandom
	}
	aead, err := coseCipher(key)
	if err != nil {
		return "", err
	}
	sealed := aead.Seal(nil, nonce, body, coseAAD(protected))
	msg := encodeCBOR(cborArrayItem(
		cborBytesItem(protected),
		cborMapItem(pair(coseLabelNonce, cborBytesItem(nonce))),
		cborBytesItem(sealed),
	))
	return "7." + base64.StdEncoding.EncodeToString(msg), nil
}

// knownCOSEAlg is true for the two algorithms Bitwarden uses for account keys.
func knownCOSEAlg(alg cborItem) bool {
	return alg.major == cborNeg && (alg.num == coseAlgXChaCha || alg.num == coseAlgXAES)
}

// coseCipher returns the cipher of a COSE key. Both take a 24-byte nonce.
func coseCipher(key Key) (cipher.AEAD, error) {
	if key.alg == coseAlgXAES {
		return newXAES256GCM(key.enc)
	}
	aead, err := chacha20poly1305.NewX(key.enc)
	if err != nil {
		return nil, errKeyFormat
	}
	return aead, nil
}

// parseCOSEKey reads an unpadded COSE_Key: symmetric, a known algorithm, a
// 16-byte key id and a 32-byte key.
func parseCOSEKey(raw []byte) (Key, error) {
	root, err := decodeCBOR(raw)
	if err != nil {
		return Key{}, errCOSEKey
	}
	fields, err := intFields(root)
	if err != nil {
		return Key{}, errCOSEKey
	}
	kty, okKty := fields[coseKeyLabelKty]
	kid, okKid := fields[coseKeyLabelKid]
	alg, okAlg := fields[coseKeyLabelAlg]
	value, okValue := fields[coseKeyLabelValue]
	if !okKty || !okKid || !okAlg || !okValue ||
		kty.major != cborUint || kty.num != coseKeyTypeSymmetric ||
		!knownCOSEAlg(alg) ||
		kid.major != cborBytes || len(kid.bytes) != keyIDLen ||
		value.major != cborBytes || len(value.bytes) != xchachaKeyLen {
		return Key{}, errCOSEKey
	}
	return Key{
		kind: keyCOSE,
		alg:  alg.num,
		enc:  append([]byte{}, value.bytes...),
		kid:  append([]byte{}, kid.bytes...),
	}, nil
}
