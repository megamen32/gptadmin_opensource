package hub

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOrderedCoordinatorPromotesReaderSnapshot(t *testing.T) {
	status := filepath.Join(t.TempDir(), "owner-status.json")
	if err := os.WriteFile(status, []byte(`{"roles":{"coordinator":{"owner_node_id":"local"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := FromEnv()
	cfg.AuthMode = "reader"
	cfg.ConfigDir = t.TempDir()
	s := &Server{
		cfg:             cfg,
		ordered:         &orderedControl{id: "local", statusFile: status},
		authInitialized: true,
		authLocalID:     "local",
		authState:       authSnapshotState{WriterID: "old-writer", Generation: 1, ReadOnly: false},
	}
	if got := s.effectiveAuthMode(); got != "writer" {
		t.Fatalf("ordered coordinator mode = %q, want writer", got)
	}
}

func TestOrderedNonCoordinatorStaysReader(t *testing.T) {
	status := filepath.Join(t.TempDir(), "owner-status.json")
	if err := os.WriteFile(status, []byte(`{"roles":{"coordinator":{"owner_node_id":"other"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := FromEnv()
	cfg.AuthMode = "writer"
	cfg.ConfigDir = t.TempDir()
	s := &Server{
		cfg:             cfg,
		ordered:         &orderedControl{id: "local", statusFile: status},
		authInitialized: true,
		authLocalID:     "local",
		authState:       authSnapshotState{WriterID: "local", Generation: 1, ReadOnly: false},
	}
	if got := s.effectiveAuthMode(); got != "reader" {
		t.Fatalf("ordered non-coordinator mode = %q, want reader", got)
	}
}
