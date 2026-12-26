package bitwarden

import (
	"encoding/json"
	"errors"
)

// OpenVault reads a sync body and returns the logins of the organisations the
// account belongs to. Items of the personal vault, deleted items, other item
// types and logins without a password are skipped and counted by reason. An
// item that cannot be decrypted is reported by id, and the rest still load. A user,
// private or organisation key that cannot be opened is an error.

const (
	itemTypeLogin = 1
	skipDeleted   = "deleted"
	skipType      = "type"
	skipPersonal  = "personal"
	skipNoPass    = "no_password"
)

var (
	errSyncFormat = errors.New("bitwarden: malformed sync response")
	errUnlock     = errors.New("bitwarden: cannot open the account keys with this password")
	errUserKey    = errors.New("bitwarden: the account key has an unsupported format")
	errOrgKey     = errors.New("bitwarden: cannot open an organisation key")
	errNoOrgKey   = errors.New("bitwarden: no key for the organisation of this item")
	errNoItemKey  = errors.New("bitwarden: no key for this login")
	errNoPrivate  = errors.New("bitwarden: the account has no private key")
)

// URI is one address of a login. Match is the Bitwarden match type, if set.
type URI struct {
	URI   string
	Match *int
}

// Login is a decrypted organisation login. Its fields are plain text.
type Login struct {
	ID             string
	OrganizationID string
	RevisionDate   string
	Name           string
	Username       string
	Password       string
	URIs           []URI
}

// Vault is the result of OpenVault. Skipped counts items by reason. Unreadable
// holds the ids of logins that are there but failed to decrypt.
type Vault struct {
	Logins     []Login
	Skipped    map[string]int
	Unreadable []string
	itemKeys   map[string]Key
}

// ItemKey returns the key of a login: its own key, or else its organisation's.
// The key is needed to write the login back.
func (v Vault) ItemKey(id string) (Key, error) {
	k, ok := v.itemKeys[id]
	if !ok {
		return Key{}, errNoItemKey
	}
	return k, nil
}

type syncDoc struct {
	Profile    profileDoc        `json:"profile"`
	Ciphers    []json.RawMessage `json:"ciphers"`
	Decryption *decryptionDoc    `json:"userDecryption"`
}

type profileDoc struct {
	Key           *string  `json:"key"`
	PrivateKey    *string  `json:"privateKey"`
	KdfType       *int     `json:"kdfType"`
	KdfIterations *int     `json:"kdfIterations"`
	KdfMemory     *int     `json:"kdfMemory"`
	KdfParallel   *int     `json:"kdfParallelism"`
	Organizations []orgDoc `json:"organizations"`
}

type orgDoc struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

type decryptionDoc struct {
	MasterPasswordUnlock *unlockDoc `json:"masterPasswordUnlock"`
}

type unlockDoc struct {
	KDF                       kdfDoc `json:"kdf"`
	Salt                      string `json:"salt"`
	MasterKeyEncryptedUserKey string `json:"masterKeyEncryptedUserKey"`
}

type kdfDoc struct {
	Type        *int `json:"kdfType"`
	Iterations  *int `json:"iterations"`
	Memory      *int `json:"memory"`
	Parallelism *int `json:"parallelism"`
}

type cipherDoc struct {
	ID             string    `json:"id"`
	Type           int       `json:"type"`
	OrganizationID string    `json:"organizationId"`
	Key            string    `json:"key"`
	Name           string    `json:"name"`
	RevisionDate   string    `json:"revisionDate"`
	DeletedDate    *string   `json:"deletedDate"`
	Login          *loginDoc `json:"login"`
}

type loginDoc struct {
	Username string   `json:"username"`
	Password string   `json:"password"`
	URIs     []uriDoc `json:"uris"`
}

type uriDoc struct {
	URI   string `json:"uri"`
	Match *int   `json:"match"`
}

// unlockFromSync picks where the user key and the KDF come from: the newer
// masterPasswordUnlock block when it is present, else the profile fields of
// the older format. The salt is empty when the account uses its address.
func unlockFromSync(doc syncDoc) (userKey, salt string, kdf Kdf, err error) {
	p := doc.Profile
	if doc.Decryption != nil && doc.Decryption.MasterPasswordUnlock != nil {
		u := doc.Decryption.MasterPasswordUnlock
		kdf, err := kdfFromFields(u.KDF.Type, u.KDF.Iterations, u.KDF.Memory, u.KDF.Parallelism)
		if err != nil || u.MasterKeyEncryptedUserKey == "" {
			return "", "", Kdf{}, errSyncFormat
		}
		return u.MasterKeyEncryptedUserKey, u.Salt, kdf, nil
	}
	if p.Key == nil || *p.Key == "" {
		return "", "", Kdf{}, errSyncFormat
	}
	kdf, err = kdfFromFields(p.KdfType, p.KdfIterations, p.KdfMemory, p.KdfParallel)
	if err != nil {
		return "", "", Kdf{}, errSyncFormat
	}
	return *p.Key, "", kdf, nil
}

// kdfFromFields builds a Kdf from optional JSON fields. A missing field is an
// error, not a zero value.
func kdfFromFields(typ, iterations, memory, parallelism *int) (Kdf, error) {
	if typ == nil || iterations == nil {
		return Kdf{}, errSyncFormat
	}
	kdf := Kdf{Type: KdfType(*typ), Iterations: *iterations}
	switch kdf.Type {
	case KdfPBKDF2:
	case KdfArgon2id:
		if memory == nil || parallelism == nil {
			return Kdf{}, errSyncFormat
		}
		kdf.Memory = *memory
		kdf.Parallelism = *parallelism
	default:
		return Kdf{}, errSyncFormat
	}
	return kdf, nil
}

// skipReason says why an item is not a login of an organisation, or "" when it is one.
func skipReason(c cipherDoc) string {
	switch {
	case c.DeletedDate != nil && *c.DeletedDate != "":
		return skipDeleted
	case c.Type != itemTypeLogin:
		return skipType
	case c.OrganizationID == "":
		return skipPersonal
	case c.Login != nil && c.Login.Password == "":
		return skipNoPass
	default:
		return ""
	}
}

// itemKey returns the key of an item: its own key, unwrapped with the
// organisation key, or else the organisation key itself.
func itemKey(c cipherDoc, orgKeys map[string]Key) (Key, error) {
	org, ok := orgKeys[c.OrganizationID]
	if !ok {
		return Key{}, errNoOrgKey
	}
	if c.Key == "" {
		return org, nil
	}
	raw, err := Decrypt(org, c.Key)
	if err != nil {
		return Key{}, err
	}
	return ParseKey(raw)
}

// openLogin decrypts the fields of a login. Any field that fails makes the whole item fail.
func openLogin(c cipherDoc, key Key) (Login, error) {
	if c.Login == nil {
		return Login{}, errSyncFormat // a format we do not know, which must not look like a deleted login
	}
	name, err := decryptOptional(key, c.Name)
	if err != nil {
		return Login{}, err
	}
	username, err := decryptOptional(key, c.Login.Username)
	if err != nil {
		return Login{}, err
	}
	password, err := decryptOptional(key, c.Login.Password)
	if err != nil {
		return Login{}, err
	}
	uris := make([]URI, 0, len(c.Login.URIs))
	for _, u := range c.Login.URIs {
		text, err := decryptOptional(key, u.URI)
		if err != nil {
			return Login{}, err
		}
		if text == "" {
			continue
		}
		uris = append(uris, URI{URI: text, Match: u.Match})
	}
	return Login{
		ID:             c.ID,
		OrganizationID: c.OrganizationID,
		RevisionDate:   c.RevisionDate,
		Name:           name,
		Username:       username,
		Password:       password,
		URIs:           uris,
	}, nil
}

func decryptOptional(key Key, enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	plain, err := Decrypt(key, enc)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// openOrgKeys opens every organisation key with the account's private key.
// The private key is opened only when there is an organisation key to open.
func openOrgKeys(p profileDoc, userKey Key) (map[string]Key, error) {
	out := map[string]Key{}
	if len(p.Organizations) == 0 {
		return out, nil
	}
	if p.PrivateKey == nil || *p.PrivateKey == "" {
		return nil, errNoPrivate
	}
	rsaKey, err := DecryptPrivateKey(userKey, *p.PrivateKey)
	if err != nil {
		return nil, errOrgKey
	}
	for _, org := range p.Organizations {
		if org.Key == "" {
			continue
		}
		raw, err := DecryptRSA(rsaKey, org.Key)
		if err != nil {
			return nil, errOrgKey
		}
		key, err := ParseKey(raw)
		if err != nil {
			return nil, errOrgKey
		}
		out[org.ID] = key
	}
	return out, nil
}

// OpenVault decrypts the logins of a sync body with the account's email and password.
func OpenVault(syncJSON []byte, email, password string) (Vault, error) {
	var doc syncDoc
	if err := json.Unmarshal(syncJSON, &doc); err != nil {
		return Vault{}, errSyncFormat
	}
	userKeyEnc, salt, kdf, err := unlockFromSync(doc)
	if err != nil {
		return Vault{}, err
	}
	if salt == "" {
		salt = email
	}
	if err := validateKdf(kdf); err != nil {
		return Vault{}, err
	}
	master, err := MasterKey(password, salt, kdf)
	if err != nil {
		return Vault{}, errUnlock
	}
	stretched, err := StretchMasterKey(master)
	if err != nil {
		return Vault{}, errUnlock
	}
	userRaw, err := Decrypt(stretched, userKeyEnc)
	if err != nil {
		return Vault{}, errUnlock
	}
	userKey, err := ParseKey(userRaw)
	if err != nil {
		return Vault{}, errUserKey
	}
	orgKeys, err := openOrgKeys(doc.Profile, userKey)
	if err != nil {
		return Vault{}, err
	}

	vault := Vault{Skipped: map[string]int{}, itemKeys: map[string]Key{}}
	for _, raw := range doc.Ciphers {
		var c cipherDoc
		if err := json.Unmarshal(raw, &c); err != nil || c.ID == "" {
			return Vault{}, errSyncFormat // without its id the item would look deleted
		}
		if reason := skipReason(c); reason != "" {
			vault.Skipped[reason]++
			continue
		}
		key, err := itemKey(c, orgKeys)
		if err != nil {
			vault.Unreadable = append(vault.Unreadable, c.ID)
			continue
		}
		login, err := openLogin(c, key)
		if err != nil {
			vault.Unreadable = append(vault.Unreadable, c.ID)
			continue
		}
		vault.Logins = append(vault.Logins, login)
		vault.itemKeys[c.ID] = key
	}
	return vault, nil
}
