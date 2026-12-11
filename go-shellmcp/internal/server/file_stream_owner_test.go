package server

import (
	"os"
	"path/filepath"
	"testing"
)

// An owner-class stream covers the machine's approved directories AND the
// configured inspect roots; a scoped stream replaces them entirely, so profile
// isolation and the symlink refusal stay intact.
func TestFileStreamPolicyOwnerClassUnionsInspectRoots(t *testing.T) {
	dir := t.TempDir()
	granted := filepath.Join(dir, "ai-race")
	inspect := filepath.Join(dir, "inspect")
	for _, path := range []string{granted, inspect} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s := New(Config{Name: "mac", InspectRoots: []string{inspect}})
	approved := []string{granted}

	scoped := s.fileStreamPolicy(FileStreamSpec{Roots: &approved})
	if got := *scoped.ReadRoots; len(got) != 1 || got[0] != granted {
		t.Fatalf("scoped roots=%v want only %s", got, granted)
	}
	owner := s.fileStreamPolicy(FileStreamSpec{Roots: &approved, OwnerClass: true})
	got := *owner.ReadRoots
	if len(got) != 2 || got[0] != granted || got[1] != inspect {
		t.Fatalf("owner roots=%v want [%s %s]", got, granted, inspect)
	}
	if same := *owner.WriteRoots; len(same) != 2 {
		t.Fatalf("owner write roots=%v", same)
	}
	// The configured fallback still applies when no roots travel with the spec.
	fallback := s.fileStreamPolicy(FileStreamSpec{OwnerClass: true})
	if got := *fallback.ReadRoots; len(got) != 1 || got[0] != inspect {
		t.Fatalf("fallback roots=%v want %s", got, inspect)
	}
}
