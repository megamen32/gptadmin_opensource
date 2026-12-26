package bitwarden

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

var updateNow = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

func legacyTestKey() Key {
	return Key{kind: keyAES, enc: seq(0, 32), mac: seq(32, 64)}
}

// cipherWith builds a cipher object for the update tests.
func cipherWith(login, history string) []byte {
	extra := ""
	if history != "" {
		extra = `"passwordHistory":` + history + `,`
	}
	return []byte(`{"id":"c1","type":1,"notes":"keep me","revisionDate":"2026-12-01T10:00:00.000Z",` +
		extra + `"login":` + login + `}`)
}

func historyLen(t *testing.T, body []byte) int {
	t.Helper()
	var doc struct {
		History []map[string]string `json:"passwordHistory"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	return len(doc.History)
}

func TestWithPasswordTable(t *testing.T) {
	oldLogin := `{"username":"u","password":"2.OLD","passwordRevisionDate":"2026-11-01T00:00:00.000Z","uris":[]}`
	tests := []struct {
		name        string
		cipher      []byte
		newPassword string
		wantErr     error
		wantHistory int
	}{
		{"plain change keeps history empty", cipherWith(oldLogin, ""), "new", nil, 1},
		{"history is capped at five", cipherWith(oldLogin, `[{"password":"a","lastUsedDate":"x"},{"password":"b","lastUsedDate":"x"},{"password":"c","lastUsedDate":"x"},{"password":"d","lastUsedDate":"x"},{"password":"e","lastUsedDate":"x"}]`), "new", nil, 5},
		{"null history", cipherWith(oldLogin, "null"), "new", nil, 1},
		{"no old password adds no entry", cipherWith(`{"username":"u","password":null,"uris":[]}`, `[{"password":"a","lastUsedDate":"x"}]`), "new", nil, 1},
		{"empty new password", cipherWith(oldLogin, ""), "", errEmptyPassword, 0},
		{"not JSON", []byte("{"), "new", errCipherFormat, 0},
		{"not an object", []byte("[]"), "new", errCipherFormat, 0},
		{"no login", []byte(`{"revisionDate":"2026-12-01T10:00:00.000Z"}`), "new", errNoLogin, 0},
		{"login is null", []byte(`{"revisionDate":"2026-12-01T10:00:00.000Z","login":null}`), "new", errNoLogin, 0},
		{"no revision date", []byte(`{"login":` + oldLogin + `}`), "new", errNoRevision, 0},
		{"history is not an array", cipherWith(oldLogin, `{"x":1}`), "new", errCipherFormat, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := WithPassword(tt.cipher, legacyTestKey(), tt.newPassword, updateNow, bytes.NewReader(make([]byte, 16)))
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := historyLen(t, body); got != tt.wantHistory {
				t.Errorf("history length = %d, want %d", got, tt.wantHistory)
			}
		})
	}
}

func TestWithPasswordFieldsAndStamps(t *testing.T) {
	oldLogin := `{"username":"u","password":"2.OLD","passwordRevisionDate":"2026-11-01T00:00:00.000Z","uris":[{"uri":"x","match":null}]}`
	body, err := WithPassword(cipherWith(oldLogin, ""), legacyTestKey(), "new", updateNow, bytes.NewReader(make([]byte, 16)))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["notes"] != "keep me" || doc["id"] != "c1" || doc["revisionDate"] != "2026-12-01T10:00:00.000Z" {
		t.Errorf("other fields changed: %v", doc)
	}
	if doc["lastKnownRevisionDate"] != "2026-12-01T10:00:00.000Z" {
		t.Errorf("lastKnownRevisionDate = %v", doc["lastKnownRevisionDate"])
	}
	login := doc["login"].(map[string]any)
	if login["passwordRevisionDate"] != "2026-12-26T12:00:00.000Z" {
		t.Errorf("passwordRevisionDate = %v", login["passwordRevisionDate"])
	}
	if login["username"] != "u" || login["uris"] == nil {
		t.Errorf("login fields changed: %v", login)
	}
	if p, _ := login["password"].(string); !strings.HasPrefix(p, "2.") || p == "2.OLD" {
		t.Errorf("password = %v, want a new type 2 string", login["password"])
	}
	history := doc["passwordHistory"].([]any)
	entry := history[0].(map[string]any)
	if entry["password"] != "2.OLD" || entry["lastUsedDate"] != "2026-11-01T00:00:00.000Z" {
		t.Errorf("history entry = %v", entry)
	}
}

func TestWithPasswordHistoryOrderNewestFirst(t *testing.T) {
	login := `{"password":"2.NEWEST_OLD","passwordRevisionDate":"2026-10-01T00:00:00.000Z"}`
	body, err := WithPassword(cipherWith(login, `[{"password":"older","lastUsedDate":"2026-09-01T00:00:00.000Z"}]`),
		legacyTestKey(), "new", updateNow, bytes.NewReader(make([]byte, 16)))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		History []map[string]string `json:"passwordHistory"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.History) != 2 || doc.History[0]["password"] != "2.NEWEST_OLD" || doc.History[1]["password"] != "older" {
		t.Errorf("history = %v", doc.History)
	}
}
