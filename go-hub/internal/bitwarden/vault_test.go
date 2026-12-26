package bitwarden

import (
	"errors"
	"reflect"
	"testing"
)

func strp(s string) *string { return &s }

func TestSkipReasonTable(t *testing.T) {
	login := &loginDoc{Password: "2.x"}
	tests := []struct {
		name string
		c    cipherDoc
		want string
	}{
		{"organisation login", cipherDoc{Type: 1, OrganizationID: "o", Login: login}, ""},
		{"deleted", cipherDoc{Type: 1, OrganizationID: "o", Login: login, DeletedDate: strp("2026-01-01")}, skipDeleted},
		{"empty deleted date is not deleted", cipherDoc{Type: 1, OrganizationID: "o", Login: login, DeletedDate: strp("")}, ""},
		{"note", cipherDoc{Type: 2, OrganizationID: "o", Login: login}, skipType},
		{"card", cipherDoc{Type: 3, OrganizationID: "o", Login: login}, skipType},
		{"personal vault", cipherDoc{Type: 1, Login: login}, skipPersonal},
		{"no login object is not a login without a password", cipherDoc{Type: 1, OrganizationID: "o"}, ""},
		{"empty password", cipherDoc{Type: 1, OrganizationID: "o", Login: &loginDoc{}}, skipNoPass},
		{"deleted wins over personal", cipherDoc{Type: 1, Login: login, DeletedDate: strp("2026-01-01")}, skipDeleted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := skipReason(tt.c); got != tt.want {
				t.Errorf("skipReason = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUnlockFromSyncTable(t *testing.T) {
	pbkdf := func(n int) *int { return &n }
	tests := []struct {
		name     string
		p        profileDoc
		d        *decryptionDoc
		wantKey  string
		wantSalt string
		wantKdf  Kdf
		wantErr  bool
	}{
		{
			name: "newer masterPasswordUnlock block wins",
			p:    profileDoc{Key: strp("2.old"), KdfType: pbkdf(0), KdfIterations: pbkdf(5000)}, d: &decryptionDoc{MasterPasswordUnlock: &unlockDoc{KDF: kdfDoc{Type: pbkdf(1), Iterations: pbkdf(2), Memory: pbkdf(16), Parallelism: pbkdf(1)}, Salt: "s", MasterKeyEncryptedUserKey: "2.new"}},
			wantSalt: "s",
			wantKey:  "2.new",
			wantKdf:  Kdf{Type: KdfArgon2id, Iterations: 2, Memory: 16, Parallelism: 1},
		},
		{
			name:    "older profile fields",
			p:       profileDoc{Key: strp("2.old"), KdfType: pbkdf(0), KdfIterations: pbkdf(5000)},
			wantKey: "2.old",
			wantKdf: Kdf{Type: KdfPBKDF2, Iterations: 5000},
		},
		{name: "no key at all", p: profileDoc{KdfType: pbkdf(0), KdfIterations: pbkdf(5000)}, wantErr: true},
		{name: "empty key", p: profileDoc{Key: strp(""), KdfType: pbkdf(0), KdfIterations: pbkdf(5000)}, wantErr: true},
		{name: "no kdf type", p: profileDoc{Key: strp("2.old"), KdfIterations: pbkdf(5000)}, wantErr: true},
		{name: "argon2 without memory", p: profileDoc{Key: strp("2.old"), KdfType: pbkdf(1), KdfIterations: pbkdf(2), KdfParallel: pbkdf(1)}, wantErr: true},
		{name: "unknown kdf", p: profileDoc{Key: strp("2.old"), KdfType: pbkdf(9), KdfIterations: pbkdf(2)}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, salt, kdf, err := unlockFromSync(syncDoc{Profile: tt.p, Decryption: tt.d})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if key != tt.wantKey || salt != tt.wantSalt || !reflect.DeepEqual(kdf, tt.wantKdf) {
				t.Errorf("key=%q kdf=%+v, want %q %+v", key, kdf, tt.wantKey, tt.wantKdf)
			}
		})
	}
}

func TestOpenVaultRejectsBadSync(t *testing.T) {
	tests := []struct {
		name string
		in   string
	}{
		{"not JSON", `{"profile":`},
		{"no profile keys", `{"profile":{},"ciphers":[]}`},
		{"an item without a readable id", `{"profile":{},"ciphers":[7]}`},
		{"kdf below the minimum", `{"profile":{"key":"2.x","kdfType":0,"kdfIterations":10},"ciphers":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := OpenVault([]byte(tt.in), "a@b.test", "pw")
			if !errors.Is(err, errSyncFormat) && !errors.Is(err, errKdfParams) {
				t.Errorf("err = %v, want a format or KDF error", err)
			}
		})
	}
}

func TestDecryptOptionalTable(t *testing.T) {
	key := legacyTestKey()
	if got, err := decryptOptional(key, ""); err != nil || got != "" {
		t.Errorf("empty field: %q, %v", got, err)
	}
	if _, err := decryptOptional(key, "2.broken"); err == nil {
		t.Error("broken field did not fail")
	}
}
