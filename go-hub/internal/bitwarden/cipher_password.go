package bitwarden

import "encoding/json"

// CipherPassword returns the login password of a cipher JSON, decrypted with
// key. It is pure: the caller reads the cipher and holds the key.
func CipherPassword(cipherJSON []byte, key Key) (string, error) {
	var c cipherDoc
	if err := json.Unmarshal(cipherJSON, &c); err != nil || c.ID == "" {
		return "", errCipherFormat
	}
	if c.Login == nil {
		return "", errNoLogin
	}
	return decryptOptional(key, c.Login.Password)
}
