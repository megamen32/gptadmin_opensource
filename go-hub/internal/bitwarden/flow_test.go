package bitwarden_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/bitwarden"
)

const (
	fakeTokenPrefix = "token-"
	newPasswordTmpl = "rotated-%s-pass"
)

// accounts returns one account in the old key format and one in the new COSE
// format. Both have an organisation with a login with its own key, a login
// without a password, a deleted one, a note, a personal item and a broken item.
func accounts(t *testing.T) []*account {
	t.Helper()
	legacy := buildAccount(t, accountConfig{
		Name: "legacy", Email: "legacy@example.test", Password: "legacy-master-pass",
		ClientID: "organization.legacy", ClientSecret: "legacy-secret-value",
		KDF: bitwarden.Kdf{Type: bitwarden.KdfPBKDF2, Iterations: 5000},
	})
	cose := buildAccount(t, accountConfig{
		Name: "cose", Email: "cose@example.test", Password: "cose-master-pass",
		ClientID: "organization.cose", ClientSecret: "cose-secret-value", COSE: true,
		KDF: bitwarden.Kdf{Type: bitwarden.KdfArgon2id, Iterations: 2, Memory: 16, Parallelism: 1},
	})
	return []*account{legacy, cose}
}

// setup starts a fake server with the given accounts and a client for it.
func setup(t *testing.T, accs ...*account) (*fakeBitwarden, bitwarden.Client) {
	t.Helper()
	f := newFakeBitwarden(t, accs...)
	t.Cleanup(func() {
		f.Mu.Lock()
		defer f.Mu.Unlock()
		if f.BadHeaders != 0 {
			t.Errorf("client sent %d requests without the required headers", f.BadHeaders)
		}
	})
	return f, bitwarden.Client{
		HTTP:        f.Server.Client(),
		IdentityURL: f.URL(),
		APIURL:      f.URL(),
		DeviceID:    fakeDeviceID,
	}
}

func intPtr(n int) *int { return &n }

func TestOpenVaultReadsLoginsInBothFormats(t *testing.T) {
	ctx := context.Background()
	for _, acc := range accounts(t) {
		t.Run(acc.Name, func(t *testing.T) {
			_, c := setup(t, acc)
			tok, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := c.Sync(ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			v, err := bitwarden.OpenVault(raw, acc.Email, acc.Password)
			if err != nil {
				t.Fatal(err)
			}

			byID := map[string]bitwarden.Login{}
			for _, l := range v.Logins {
				byID[l.ID] = l
			}
			if len(v.Logins) != 2 || len(byID) != 2 {
				t.Fatalf("logins = %+v, want the shared login and the own-key login", v.Logins)
			}
			shared := byID["c-shared"]
			wantShared := bitwarden.Login{
				ID: "c-shared", OrganizationID: fakeOrgID, RevisionDate: fakeModified,
				Name: "Shared Mail", Username: "agent-user", Password: "shared-old-pass",
				URIs: []bitwarden.URI{
					{URI: "https://mail.example.test/login"},
					{URI: "androidapp://com.example.app"},
					{URI: "https://regex.example.test/.*", Match: intPtr(4)},
				},
			}
			if !reflect.DeepEqual(shared, wantShared) {
				t.Errorf("shared login = %+v, want %+v", shared, wantShared)
			}
			own := byID["c-own"]
			if own.Name != "Own Key Login" || own.Username != "own-user" || own.Password != "own-old-pass" {
				t.Errorf("own-key login = %+v", own)
			}
			wantSkipped := map[string]int{"deleted": 1, "no_password": 1, "personal": 1, "type": 1}
			if !reflect.DeepEqual(v.Skipped, wantSkipped) {
				t.Errorf("skipped = %v, want %v", v.Skipped, wantSkipped)
			}
			if !reflect.DeepEqual(v.Unreadable, []string{"c-broken"}) {
				t.Errorf("unreadable = %v, want the broken item", v.Unreadable)
			}
		})
	}
}

func TestWrongPasswordFailsWithoutSecrets(t *testing.T) {
	ctx := context.Background()
	const wrong = "not-the-master-password"
	for _, acc := range accounts(t) {
		t.Run(acc.Name, func(t *testing.T) {
			_, c := setup(t, acc)
			tok, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := c.Sync(ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			_, err = bitwarden.OpenVault(raw, acc.Email, wrong)
			if err == nil {
				t.Fatal("OpenVault with a wrong password succeeded")
			}
			for _, secret := range []string{wrong, acc.Password, acc.ClientSecret, fakeTokenPrefix + acc.ClientID, "shared-old-pass"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error text contains a secret: %q", err.Error())
				}
			}
		})
	}
}

func TestWithPasswordRoundTrip(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		acc  int // index into accounts
		id   string
	}{
		{"old format, organisation key", 0, "c-shared"},
		{"old format, own key", 0, "c-own"},
		{"new format, organisation key", 1, "c-shared"},
		{"new format, own XChaCha key", 1, "c-own"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			acc := accounts(t)[tc.acc]
			_, c := setup(t, acc)
			tok, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
			if err != nil {
				t.Fatal(err)
			}
			before, err := c.Sync(ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			v, err := bitwarden.OpenVault(before, acc.Email, acc.Password)
			if err != nil {
				t.Fatal(err)
			}
			key, err := v.ItemKey(tc.id)
			if err != nil {
				t.Fatal(err)
			}
			current, err := c.GetCipher(ctx, tok, tc.id)
			if err != nil {
				t.Fatal(err)
			}
			newPass := fmt.Sprintf(newPasswordTmpl, tc.id)
			body, err := bitwarden.WithPassword(current, key, newPass, now, rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.PutCipher(ctx, tok, tc.id, body); err != nil {
				t.Fatal(err)
			}

			after, err := c.Sync(ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			v2, err := bitwarden.OpenVault(after, acc.Email, acc.Password)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, l := range v2.Logins {
				if l.ID == tc.id {
					found = true
					if l.Password != newPass {
						t.Errorf("password after write = %q, want %q", l.Password, newPass)
					}
				}
			}
			if !found {
				t.Fatalf("login %s missing after write", tc.id)
			}

			old := cipherByID(t, before, tc.id)
			now2 := cipherByID(t, after, tc.id)
			checkUnchangedExceptPassword(t, old, now2)
		})
	}
}

// cipherByID finds one cipher object in a sync body.
func cipherByID(t *testing.T, sync []byte, id string) map[string]any {
	t.Helper()
	var doc struct {
		Ciphers []map[string]any `json:"ciphers"`
	}
	if err := json.Unmarshal(sync, &doc); err != nil {
		t.Fatal(err)
	}
	for _, c := range doc.Ciphers {
		if c["id"] == id {
			return c
		}
	}
	t.Fatalf("cipher %s not in sync", id)
	return nil
}

// checkUnchangedExceptPassword compares a cipher before and after a password change.
func checkUnchangedExceptPassword(t *testing.T, before, after map[string]any) {
	t.Helper()
	for k, v := range before {
		if k == "login" || k == "data" || k == "passwordHistory" || k == "lastKnownRevisionDate" {
			continue
		}
		if !reflect.DeepEqual(v, after[k]) {
			t.Errorf("field %s changed: %v -> %v", k, v, after[k])
		}
	}
	bl := before["login"].(map[string]any)
	al := after["login"].(map[string]any)
	for k, v := range bl {
		if k == "password" || k == "passwordRevisionDate" {
			continue
		}
		if !reflect.DeepEqual(v, al[k]) {
			t.Errorf("login field %s changed", k)
		}
	}
	if al["password"] == bl["password"] {
		t.Error("password was not replaced")
	}
	if al["passwordRevisionDate"] != "2026-12-26T12:00:00.000Z" {
		t.Errorf("passwordRevisionDate = %v", al["passwordRevisionDate"])
	}
	history, ok := after["passwordHistory"].([]any)
	if !ok || len(history) != 1 {
		t.Fatalf("passwordHistory = %v, want one entry", after["passwordHistory"])
	}
	entry := history[0].(map[string]any)
	if entry["password"] != bl["password"] {
		t.Error("history does not hold the old encrypted password")
	}
	if entry["lastUsedDate"] != bl["passwordRevisionDate"] {
		t.Errorf("history lastUsedDate = %v", entry["lastUsedDate"])
	}
	if after["lastKnownRevisionDate"] != before["revisionDate"] {
		t.Errorf("lastKnownRevisionDate = %v, want %v", after["lastKnownRevisionDate"], before["revisionDate"])
	}
}

func TestHTTPErrorsCarryStatusOnly(t *testing.T) {
	ctx := context.Background()
	for _, acc := range accounts(t)[:1] {
		t.Run("token refused", func(t *testing.T) {
			f, c := setup(t, acc)
			f.TokenStatus = 400
			_, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
			assertHTTPStatus(t, err, 400, acc.ClientSecret)
		})
		t.Run("rate limited", func(t *testing.T) {
			f, c := setup(t, acc)
			tok, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
			if err != nil {
				t.Fatal(err)
			}
			f.SyncStatus = 429
			_, err = c.Sync(ctx, tok)
			assertHTTPStatus(t, err, 429, tok.String())
		})
		t.Run("truncated sync body", func(t *testing.T) {
			f, c := setup(t, acc)
			tok, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
			if err != nil {
				t.Fatal(err)
			}
			f.Truncate = true
			raw, err := c.Sync(ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			_, err = bitwarden.OpenVault(raw, acc.Email, acc.Password)
			if err == nil {
				t.Fatal("truncated JSON was accepted")
			}
			for _, s := range []string{acc.Password, acc.ClientSecret, tok.String()} {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error text contains a secret: %q", err.Error())
				}
			}
		})
		t.Run("redirect to another host", func(t *testing.T) {
			other := httptest.NewServer(nil)
			t.Cleanup(other.Close)
			f, c := setup(t, acc)
			tok, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
			if err != nil {
				t.Fatal(err)
			}
			f.RedirectTo = other.URL + "/sync"
			if _, err := c.Sync(ctx, tok); err == nil {
				t.Fatal("sync followed a redirect to another host")
			}
		})
	}
}

func assertHTTPStatus(t *testing.T, err error, status int, secret string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	var he *bitwarden.HTTPError
	if !errors.As(err, &he) || he.Status != status {
		t.Fatalf("error = %v, want HTTPError with status %d", err, status)
	}
	if secret != "" && strings.Contains(err.Error(), secret) {
		t.Errorf("error text contains a secret: %q", err.Error())
	}
}
