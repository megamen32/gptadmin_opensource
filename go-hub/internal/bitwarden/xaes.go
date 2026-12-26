package bitwarden

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
)

// newXAES256GCM is XAES-256-GCM (c2sp.org/XAES-256-GCM): AES-256-GCM with a
// 24-byte nonce. The first 12 bytes of the nonce derive the key of one message
// (NIST SP 800-108 counter mode with AES-CMAC), the last 12 are its GCM nonce.
func newXAES256GCM(key []byte) (cipher.AEAD, error) {
	if len(key) != xaesKeyLen {
		return nil, errKeyLength
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errKeyFormat
	}
	x := &xaes{block: block}
	block.Encrypt(x.k1[:], x.k1[:])
	var carry byte
	for i := len(x.k1) - 1; i >= 0; i-- {
		x.k1[i], carry = x.k1[i]<<1|carry, x.k1[i]>>7
	}
	x.k1[len(x.k1)-1] ^= carry * 0x87
	return x, nil
}

const (
	xaesKeyLen   = 32
	xaesNonceLen = 24
	xaesTagLen   = 16
	xaesSplit    = 12
)

type xaes struct {
	block cipher.Block
	k1    [aes.BlockSize]byte
}

func (x *xaes) NonceSize() int { return xaesNonceLen }
func (x *xaes) Overhead() int  { return xaesTagLen }

// message returns the AES-256-GCM of one message.
func (x *xaes) message(nonce []byte) cipher.AEAD {
	if len(nonce) != xaesNonceLen {
		panic("bitwarden: incorrect nonce length given to XAES-256-GCM") // the cipher.AEAD contract
	}
	key := make([]byte, 0, xaesKeyLen)
	for counter := byte(1); counter <= 2; counter++ {
		var m [aes.BlockSize]byte
		m[1], m[2] = counter, 'X'
		copy(m[4:], nonce[:xaesSplit])
		subtle.XORBytes(m[:], m[:], x.k1[:])
		x.block.Encrypt(m[:], m[:])
		key = append(key, m[:]...)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // the key is always 32 bytes
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		panic(err) // AES always has the block size of GCM
	}
	return gcm
}

func (x *xaes) Seal(dst, nonce, plaintext, data []byte) []byte {
	return x.message(nonce).Seal(dst, nonce[xaesSplit:], plaintext, data)
}

func (x *xaes) Open(dst, nonce, ciphertext, data []byte) ([]byte, error) {
	return x.message(nonce).Open(dst, nonce[xaesSplit:], ciphertext, data)
}
