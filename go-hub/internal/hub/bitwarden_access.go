package hub

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// Pure rules of the Bitwarden sync: the access secret, the key of the hashes,
// when a full read is due, and the retry delay.

const (
	bitwardenFullEvery  = 5 * time.Minute // a permanent delete does not change the revision
	bitwardenMinBackoff = 2 * time.Minute
	bitwardenMaxBackoff = 60 * time.Minute
	bitwardenKeyLabel   = "gptadmin bitwarden sync v1"
)

var errBitwardenAccess = errors.New("the Bitwarden access secret is missing or malformed")

// bitwardenAccess is the JSON value of the access secret.
type bitwardenAccess struct {
	Email        string `json:"email"`
	Password     string `json:"password"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

// parseAccess reads the access secret. All four fields are required and no
// other field is accepted.
func parseAccess(raw string) (bitwardenAccess, error) {
	var a bitwardenAccess
	d := json.NewDecoder(bytes.NewReader([]byte(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(&a); err != nil {
		return bitwardenAccess{}, errBitwardenAccess
	}
	if err := d.Decode(&struct{}{}); err != io.EOF {
		return bitwardenAccess{}, errBitwardenAccess
	}
	if a.Email == "" || a.Password == "" || a.ClientID == "" || a.ClientSecret == "" {
		return bitwardenAccess{}, errBitwardenAccess
	}
	return a, nil
}

// syncKey is the key of the value hashes. It depends on the API key, so a
// stored hash does not reveal the password without that key.
func syncKey(clientSecret string) []byte {
	h := hmac.New(sha256.New, []byte(clientSecret))
	h.Write([]byte(bitwardenKeyLabel))
	return h.Sum(nil)
}

// fullSyncState holds what a round knows before it decides on a full read.
type fullSyncState struct {
	Now            time.Time
	LastFull       time.Time
	LastRevision   int64
	Revision       int64
	LocalChanged   bool
	MissingPending bool
}

// needFullSync is true when the revision changed, a local value differs from
// its hash, an item is counted as missing, or the last full read is old.
func needFullSync(s fullSyncState) bool {
	return s.LastFull.IsZero() || s.Revision != s.LastRevision || s.LocalChanged || s.MissingPending ||
		!s.Now.Before(s.LastFull.Add(bitwardenFullEvery))
}

// nextBackoff doubles the wait after a transient failure, from 2 minutes up to 60.
func nextBackoff(current time.Duration) time.Duration {
	if current < bitwardenMinBackoff {
		return bitwardenMinBackoff
	}
	if next := current * 2; next < bitwardenMaxBackoff {
		return next
	}
	return bitwardenMaxBackoff
}

// bitwardenStatusAnswer is the bitwarden_sync part of secret_status. It is
// shown only when the setting is on and the last round failed.
func bitwardenStatusAnswer(enabled bool, lastErr string, lastOK time.Time) map[string]any {
	if !enabled || lastErr == "" {
		return nil
	}
	out := map[string]any{"error": lastErr}
	if !lastOK.IsZero() {
		out["last_ok"] = lastOK
	}
	return out
}
