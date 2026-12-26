package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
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

func keepStorage(t *testing.T, s *Server) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.storageLoop(ctx) }()
	t.Cleanup(func() { stop(); <-done })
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
	keepStorage(t, s)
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
	keepStorage(t, s)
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
