package server

import (
	"path/filepath"
	"testing"
)

// Owner-class streams and streams without delivered roots run unrestricted
// under the OS permissions (shell parity); scoped profiles keep their exact
// roots and the symlink refusal.
func TestFileStreamPolicyOwnerClassRunsUnrestricted(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{Name: "mac", InspectRoots: []string{filepath.Join(dir, "spool")}})
	if policy := s.fileStreamPolicy(FileStreamSpec{OwnerClass: true}); policy != nil {
		t.Fatalf("owner-class stream policy = %v, want unrestricted nil", policy)
	}
	if policy := s.fileStreamPolicy(FileStreamSpec{}); policy != nil {
		t.Fatalf("roots-less stream policy = %v, want unrestricted nil", policy)
	}
	approved := filepath.Join(dir, "approved")
	scoped := s.fileStreamPolicy(FileStreamSpec{Roots: &[]string{approved}})
	if scoped == nil || scoped.ReadRoots == nil || len(*scoped.ReadRoots) != 1 || (*scoped.ReadRoots)[0] != approved {
		t.Fatalf("scoped stream policy must keep its exact roots: %v", scoped)
	}
}
