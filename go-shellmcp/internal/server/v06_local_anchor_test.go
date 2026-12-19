package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
)

func TestExplicitV06LocalRightsConfigOnlyOpensAnEmptyStore(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "explicit-v06.json")
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	owner := security.B64(pub)
	s := &Server{cfg: Config{IdentityDir: dir}, identity: &security.Identity{ServerID: "local-executor"}}
	assertNoStore := func() {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				t.Fatal("created store without exact opt-in")
			}
		}
	}
	if got, err := s.openExplicitV06Rights(""); err != nil || got != nil {
		t.Fatalf("default changed: %v", err)
	}
	assertNoStore()
	for _, tc := range []struct{ name, raw string }{
		{"partial", `{"executor":"local-executor","domain":"sample"}`},
		{"wrong executor", `{"executor":"other-executor","domain":"sample","owner_public_key":"` + owner + `"}`},
		{"wrong domain", `{"executor":"local-executor","domain":"","owner_public_key":"` + owner + `"}`},
		{"malformed owner pin", `{"executor":"local-executor","domain":"sample","owner_public_key":"x"}`},
		{"duplicate pin", `{"executor":"local-executor","domain":"sample","owner_public_key":"x","owner_public_key":"` + owner + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := s.openExplicitV06Rights(path); got != nil || err == nil {
				t.Fatal("invalid binding accepted")
			}
			assertNoStore()
		})
	}
	valid := []byte(`{"executor":"local-executor","domain":"sample","owner_public_key":"` + owner + `"}`)
	if err := os.WriteFile(path, valid, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if got, err := s.openExplicitV06Rights(path); got != nil || err == nil {
		t.Fatal("nonprivate file accepted")
	}
	assertNoStore()
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := s.openExplicitV06Rights(path)
	if err != nil || got == nil {
		t.Fatalf("valid local binding refused: %v", err)
	}
	rights, err := got.Read("local-executor", originalenvelope.PublicKey(pub))
	if rights.CurrentVersion != 0 || len(rights.Record.Allow) != 0 {
		t.Fatal("opening configuration granted rights")
	}
	got, err = s.openExplicitV06Rights(path)
	if err != nil || got == nil {
		t.Fatalf("reopen failed: %v", err)
	}
}
