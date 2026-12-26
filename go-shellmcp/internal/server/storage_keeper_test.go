package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
)

func TestStoragePauseGrowsWithTheWalk(t *testing.T) {
	for _, c := range []struct{ took, want time.Duration }{
		{0, time.Minute},
		{time.Second, time.Minute},
		{10 * time.Second, 500 * time.Second},
		{10 * time.Minute, storageIdle},
	} {
		if got := storagePause(c.took); got != c.want {
			t.Errorf("a walk of %s is followed by a pause of %s, want %s", c.took, got, c.want)
		}
	}
}

// A detached worker has no storageLoop: a change there must not block it.
func TestStorageChangeNeverBlocks(t *testing.T) {
	s := New(Config{})
	defer s.Close()
	for range 3 {
		s.storageChanged()
		s.storageUrgent()
	}
}

// countedBytes walks now and returns what the heartbeat would report.
func countedBytes(t *testing.T, s *Server) int64 {
	t.Helper()
	if err := s.enforceStorage(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s.storageStats().StorageBytes
}

func fillHistory(t *testing.T, s *Server, files int, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(s.historyDir(), 0700); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-age)
	for i := range files / 2 {
		for _, suffix := range []string{".meta", ".result"} {
			path := filepath.Join(s.historyDir(), fmt.Sprintf("kept%06d%s", i, suffix))
			if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func keeperServer(t *testing.T, change func(*Config)) *Server {
	t.Helper()
	root := t.TempDir()
	cfg := Config{Name: "kept", SpillDir: filepath.Join(root, "spool"), OutboxDir: filepath.Join(root, "spool", "outbox"), AuditLog: filepath.Join(root, "audit.jsonl"), SpoolRetention: 7 * 24 * time.Hour}
	if change != nil {
		change(&cfg)
	}
	s := New(cfg)
	t.Cleanup(func() { s.Close() })
	return s
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

func TestExpiredHistoryGoesByItself(t *testing.T) {
	s := keeperServer(t, func(c *Config) { c.SpoolRetention = time.Hour })
	fillHistory(t, s, 40, 2*time.Hour)
	fresh := filepath.Join(s.historyDir(), "fresh.meta")
	if err := os.WriteFile(fresh, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.keepStorage(t.Context()))
	s.storageChanged()
	eventually(t, "expired history stays", func() bool {
		left, err := os.ReadDir(s.historyDir())
		return err == nil && len(left) == 1 && left[0].Name() == "fresh.meta"
	})
}

// A backup that does not fit is not left over the limit until the next walk.
func TestBackupOverTheLimitDoesNotWaitForThePause(t *testing.T) {
	home := t.TempDir()
	s := keeperServer(t, func(c *Config) { c.DefaultHome = home; c.StorageLimitBytes = 100 << 10 })
	t.Cleanup(s.keepStorage(t.Context()))
	s.storageChanged()
	eventually(t, "the first walk never came", func() bool { return s.storageEffectiveLimit.Load() > 0 })
	big := filepath.Join(home, "big")
	if err := os.WriteFile(big, make([]byte, 80<<10), 0600); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"one", "two"} {
		if _, err := s.mcpFileBackup(map[string]any{"path": big, "label": label}); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "two backups of 80 KB stay under a limit of 100 KB", func() bool {
		var size int64
		filepath.WalkDir(s.fileBackupRoot(), func(_ string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if info, err := d.Info(); err == nil {
					size += info.Size()
				}
			}
			return nil
		})
		return size <= 100<<10
	})
}

// Without a Hub the executor talks over stdio. Nobody else walks there.
func TestStdioExecutorKeepsStorageToo(t *testing.T) {
	s := keeperServer(t, func(c *Config) { c.SpoolRetention = time.Hour })
	fillHistory(t, s, 40, 2*time.Hour)
	in, client := io.Pipe()
	served := make(chan error, 1)
	go func() { served <- s.ServeMCPStdio(t.Context(), in, io.Discard) }()
	s.storageChanged()
	eventually(t, "nobody accounts for storage over stdio", func() bool {
		left, err := os.ReadDir(s.historyDir())
		return err == nil && len(left) == 0
	})
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

// An executor with its own signed authority serves HTTP before any Hub loop.
func TestStandaloneExecutorKeepsStorageToo(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	identity, err := security.LoadIdentity(dir, "kept")
	if err != nil {
		t.Fatal(err)
	}
	owner, ownerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hubKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	policy := authority.Policy{Owner: "owner", Executor: identity.ServerID, Subject: "client", Version: 1, Rights: []string{"shell.exec"}}
	fence := authority.Fence{Owner: "owner", Executor: identity.ServerID, Coordinator: "one", Epoch: 1}
	policyBytes, policyErr := authority.PolicySigningBytes(policy)
	fenceBytes, fenceErr := authority.FenceSigningBytes(fence)
	if err := errors.Join(policyErr, fenceErr); err != nil {
		t.Fatal(err)
	}
	config, bundle := filepath.Join(dir, "authority.json"), filepath.Join(dir, "signed-state.json")
	for path, value := range map[string]any{
		config: map[string]any{"owner": "owner", "executor": identity.ServerID, "subject": "client",
			"owner_public_key": security.B64(owner), "coordinators": []string{"one"}, "legacy_coordinator": "one",
			"signed_state_file": bundle, "ordered_file_root": t.TempDir()},
		bundle: map[string]any{"policy": authority.SignedPolicy{Record: policy, Signature: ed25519.Sign(ownerKey, policyBytes)},
			"fence": authority.SignedFence{Record: fence, Signature: ed25519.Sign(ownerKey, fenceBytes)}},
	} {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	s := keeperServer(t, func(c *Config) {
		c.SpoolRetention, c.Addr, c.IdentityDir, c.LocalAuthorityConfig = time.Hour, "127.0.0.1:0", dir, config
		c.HubPublicKey = security.B64(hubKey)
	})
	fillHistory(t, s, 40, 2*time.Hour)
	ctx, stop := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- s.serveExecutor(ctx) }()
	s.storageChanged()
	eventually(t, "nobody accounts for storage", func() bool {
		left, err := os.ReadDir(s.historyDir())
		return err == nil && len(left) == 0
	})
	stop()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}
