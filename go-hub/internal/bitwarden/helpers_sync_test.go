package bitwarden_test

import (
	"context"
	"testing"

	"github.com/megamen32/gptadmin/go-hub/internal/bitwarden"
)

func TestRevisionDateReadsTheAccountRevision(t *testing.T) {
	ctx := context.Background()
	acc := accounts(t)[1]
	f, c := setup(t, acc)
	tok, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
	check(t, err)
	rev, err := c.RevisionDate(ctx, tok)
	check(t, err)
	if rev != f.Revision || rev == 0 {
		t.Fatalf("revision = %d, want %d", rev, f.Revision)
	}
	f.Mu.Lock()
	f.Revision++
	f.Mu.Unlock()
	next, err := c.RevisionDate(ctx, tok)
	check(t, err)
	if next != rev+1 {
		t.Fatalf("revision after a change = %d, want %d", next, rev+1)
	}
}

func TestCipherPasswordDecryptsTheLoginPassword(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		acc  int
		id   string
		want string
	}{
		{0, "c-shared", "shared-old-pass"},
		{0, "c-own", "own-old-pass"},
		{1, "c-shared", "shared-old-pass"},
		{1, "c-own", "own-old-pass"},
	}
	for _, tc := range cases {
		acc := accounts(t)[tc.acc]
		_, c := setup(t, acc)
		tok, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
		check(t, err)
		raw, err := c.Sync(ctx, tok)
		check(t, err)
		v, err := bitwarden.OpenVault(raw, acc.Email, acc.Password)
		check(t, err)
		key, err := v.ItemKey(tc.id)
		check(t, err)
		cipher, err := c.GetCipher(ctx, tok, tc.id)
		check(t, err)
		got, err := bitwarden.CipherPassword(cipher, key)
		check(t, err)
		if got != tc.want {
			t.Fatalf("%s/%s: password = %q, want %q", acc.Name, tc.id, got, tc.want)
		}
		other, err := v.ItemKey("c-shared")
		check(t, err)
		if tc.id == "c-own" {
			if _, err := bitwarden.CipherPassword(cipher, other); err == nil {
				t.Fatalf("%s: a wrong key opened the password", acc.Name)
			}
		}
	}
	if _, err := bitwarden.CipherPassword([]byte(`{"login":null}`), bitwarden.Key{}); err == nil {
		t.Fatal("a cipher without an id was accepted")
	}
}
