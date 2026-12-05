package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// An invalid Raft path distinguishes reaching the ordinary initializer from
// accidentally starting the ordered backend or silently skipping Raft.
func TestOrderedFlagOffPreservesConfiguredRaft(t *testing.T) {
	t.Setenv("GPTADMIN_MESH_MODE", "raft")
	cfg := FromEnv()
	cfg.ConfigDir = t.TempDir()
	cfg.QuorumConfigFile = filepath.Join(cfg.ConfigDir, "missing-raft-config")
	cfg.AuthMode = "writer"
	s := &Server{cfg: cfg}
	if err := s.startOrdered(context.Background()); err != nil || s.ordered != nil {
		t.Fatalf("ordered enabled by default: %v", err)
	}
	if err := s.openQuorum(); err == nil {
		t.Fatal("configured Raft startup unexpectedly skipped")
	}
}

func TestFromEnvDefaultsToOrderedWithRaftEscapeHatch(t *testing.T) {
	t.Setenv("GPTADMIN_MESH_MODE", "")
	if got := FromEnv().MeshMode; got != "ordered" {
		t.Fatalf("default mesh mode = %q, want ordered", got)
	}
	t.Setenv("GPTADMIN_MESH_MODE", "raft")
	if got := FromEnv().MeshMode; got != "raft" {
		t.Fatalf("explicit mesh mode = %q, want raft", got)
	}
}

func TestOrderedModeStartsWithoutOptionalMeshConfig(t *testing.T) {
	cfg := FromEnv()
	cfg.MeshMode = "ordered"
	cfg.ConfigDir = t.TempDir()
	cfg.OrderedConfigFile = filepath.Join(cfg.ConfigDir, "missing-ordered.json")
	cfg.QuorumConfigFile = filepath.Join(cfg.ConfigDir, "legacy-raft.json")
	s := New(cfg)
	if err := s.startOrdered(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.ordered == nil || s.quorumPrivateTLS != nil {
		t.Fatalf("standalone ordered startup did not stay local: ordered=%v tls=%v", s.ordered != nil, s.quorumPrivateTLS != nil)
	}
}

func TestOrderedModeTreatsEmptyMeshConfigAsStandalone(t *testing.T) {
	root := t.TempDir()
	orderedConfig := filepath.Join(root, "ordered.json")
	if err := os.WriteFile(orderedConfig, []byte(`{"node_id":"local","peers":null,"status_file":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := FromEnv()
	cfg.MeshMode = "ordered"
	cfg.ConfigDir = root
	cfg.OrderedConfigFile = orderedConfig
	s := New(cfg)
	if err := s.startOrdered(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.ordered == nil || s.quorumPrivateTLS != nil {
		t.Fatalf("empty ordered config did not stay standalone: ordered=%v tls=%v", s.ordered != nil, s.quorumPrivateTLS != nil)
	}
}
