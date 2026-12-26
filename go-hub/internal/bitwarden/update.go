package bitwarden

import (
	"encoding/json"
	"errors"
	"io"
	"time"
)

// WithPassword builds the PUT body for a password change. Every field of the
// cipher stays as it was, except the "data" copy, which the server makes anew, login.password, login.passwordRevisionDate,
// passwordHistory and lastKnownRevisionDate. The old password goes to the top
// of the history, which keeps at most maxPasswordHistory entries.

const (
	maxPasswordHistory = 5
	revisionTimeLayout = "2006-01-02T15:04:05.000Z"
)

var (
	errCipherFormat  = errors.New("bitwarden: malformed cipher JSON")
	errNoLogin       = errors.New("bitwarden: cipher has no login")
	errNoRevision    = errors.New("bitwarden: cipher has no revision date")
	errEmptyPassword = errors.New("bitwarden: the new password is empty")
)

// WithPassword returns the cipher with a new password, encrypted with key. now
// and rand are passed in, so the result depends only on the inputs.
func WithPassword(cipherJSON []byte, key Key, newPassword string, now time.Time, rand io.Reader) ([]byte, error) {
	if newPassword == "" {
		return nil, errEmptyPassword
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(cipherJSON, &doc); err != nil || doc == nil {
		return nil, errCipherFormat
	}
	var login map[string]json.RawMessage
	if err := json.Unmarshal(doc["login"], &login); err != nil || login == nil {
		return nil, errNoLogin
	}
	var revision string
	if err := json.Unmarshal(doc["revisionDate"], &revision); err != nil || revision == "" {
		return nil, errNoRevision
	}
	var oldPassword string
	if raw, ok := login["password"]; ok {
		if err := json.Unmarshal(raw, &oldPassword); err != nil {
			oldPassword = ""
		}
	}
	var previousChange string
	if raw, ok := login["passwordRevisionDate"]; ok {
		if err := json.Unmarshal(raw, &previousChange); err != nil {
			previousChange = ""
		}
	}
	if previousChange == "" {
		previousChange = revision
	}

	stamp := now.UTC().Format(revisionTimeLayout)
	enc, err := Encrypt(key, []byte(newPassword), rand)
	if err != nil {
		return nil, err
	}
	history, err := passwordHistory(doc["passwordHistory"], oldPassword, previousChange)
	if err != nil {
		return nil, errCipherFormat
	}

	login["password"], err = json.Marshal(enc)
	if err != nil {
		return nil, errCipherFormat
	}
	login["passwordRevisionDate"], err = json.Marshal(stamp)
	if err != nil {
		return nil, errCipherFormat
	}
	doc["login"], err = json.Marshal(login)
	if err != nil {
		return nil, errCipherFormat
	}
	doc["passwordHistory"], err = json.Marshal(history)
	if err != nil {
		return nil, errCipherFormat
	}
	doc["lastKnownRevisionDate"], err = json.Marshal(revision)
	if err != nil {
		return nil, errCipherFormat
	}
	delete(doc, "data") // a second copy of the login; the server would take the old password from it
	return json.Marshal(doc)
}

// passwordHistory puts the old password first and keeps the existing entries
// up to the limit. Nothing is added when there was no old password.
func passwordHistory(existing json.RawMessage, oldPassword, lastUsed string) ([]json.RawMessage, error) {
	var entries []json.RawMessage
	if len(existing) > 0 && string(existing) != "null" {
		if err := json.Unmarshal(existing, &entries); err != nil {
			return nil, errCipherFormat
		}
	}
	if oldPassword != "" {
		entry, err := json.Marshal(map[string]string{"password": oldPassword, "lastUsedDate": lastUsed})
		if err != nil {
			return nil, errCipherFormat
		}
		entries = append([]json.RawMessage{entry}, entries...)
	}
	if len(entries) > maxPasswordHistory {
		entries = entries[:maxPasswordHistory]
	}
	if entries == nil {
		entries = []json.RawMessage{}
	}
	return entries, nil
}
