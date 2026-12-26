package server

import (
	"fmt"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHistoryQuotaKeepsActiveAndNewest(t *testing.T) {
	s := New(Config{OutboxDir: t.TempDir(), StorageLimitBytes: 80, SpoolRetention: 24 * time.Hour})
	defer s.Close()
	if err := os.MkdirAll(s.historyDir(), 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i, id := range []string{"active", "old", "new"} {
		for _, suffix := range []string{".meta", ".result"} {
			path := filepath.Join(s.historyDir(), id+suffix)
			if err := os.WriteFile(path, make([]byte, 20), 0600); err != nil {
				t.Fatal(err)
			}
			stamp := now.Add(time.Duration(i-3) * 2 * time.Hour)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.callbackCancels["active"] = func() {}
	if err := s.enforceStorage(t.Context()); err != nil || s.storageOverflowBytes.Load() != 40 {
		t.Fatalf("initial quota: %d, %v", s.storageOverflowBytes.Load(), err)
	}
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- s.pruneHistory(t.Context(), now) }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(s.historyDir())
	if err != nil || len(files) != 4 || files[0].Name() != "active.meta" || files[1].Name() != "active.result" || files[2].Name() != "new.meta" || files[3].Name() != "new.result" || s.storageOverflowBytes.Load() != 0 {
		t.Fatalf("retained %v overflow=%d err=%v", files, s.storageOverflowBytes.Load(), err)
	}
}

func TestServerOwnedDisposableDataSharesOneBudget(t *testing.T) {
	root := t.TempDir()
	spill := filepath.Join(root, "spill")
	outbox := filepath.Join(root, "outbox")
	auditPath := filepath.Join(root, "logs", "audit.jsonl")
	home := filepath.Join(root, "home")
	backup := filepath.Join(home, ".gptadmin", "file-backups", "old", "artifact")
	paths := []string{filepath.Join(spill, "old.out"), filepath.Join(outbox, "job.json"), auditPath, backup}
	for i, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, 40), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(int64(i+1), 0)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	unrelated := filepath.Join(root, "logs", "keep.log")
	if err := os.WriteFile(unrelated, make([]byte, 80), 0o600); err != nil {
		t.Fatal(err)
	}

	s := New(Config{SpillDir: spill, OutboxDir: outbox, AuditLog: auditPath, DefaultHome: home, StorageLimitBytes: 100})
	defer s.Close()
	if err := s.enforceStorage(t.Context()); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil {
			total += info.Size()
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	// Spills, pending receipts and the open audit are mandatory (120 bytes).
	// Retain them over budget and reclaim only the disposable backup.
	if total != 120 || s.storageOverflowBytes.Load() != 20 {
		t.Fatalf("mandatory bytes=%d overflow=%d, want 120 and 20", total, s.storageOverflowBytes.Load())
	}
	for _, path := range paths[:3] {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("mandatory data removed %s: %v", path, err)
		}
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("disposable backup was not reclaimed: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated sibling log was removed: %v", err)
	}
}

func TestPendingReceiptAndSpillSurviveAllStorageCleanup(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprint(nested), func(t *testing.T) {
			root := t.TempDir()
			spill := filepath.Join(root, "spill")
			outbox := filepath.Join(root, "outbox")
			if nested {
				outbox = filepath.Join(spill, "outbox")
			}
			s := New(Config{SpillDir: spill, OutboxDir: outbox, StorageLimitBytes: 1, SpoolRetention: time.Hour})
			defer s.Close()
			if err := os.MkdirAll(spill, 0700); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(spill, "pending.stdout")
			if err := os.WriteFile(output, []byte("irreplaceable stdout"), 0600); err != nil {
				t.Fatal(err)
			}
			past := time.Now().Add(-48 * time.Hour)
			os.Chtimes(output, past, past)
			if err := s.storeOutbox(hub.TaskResult{ID: "pending", Result: map[string]any{"stdout_path": output}}); err != nil {
				t.Fatal(err)
			}
			if err := s.enforceStorage(t.Context()); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{output, filepath.Join(outbox, "pending.json")} {
				if _, err := os.Stat(p); err != nil {
					t.Fatalf("mandatory data removed %s: %v", p, err)
				}
			}
		})
	}
}

func TestHistoryQuotaNeverEvictsFreshReceipts(t *testing.T) {
	now := time.Now()
	if quotaMayEvictHistory(now, now.Add(-time.Minute), 1<<30) {
		t.Fatal("a minute-old receipt must survive a permanent overflow")
	}
	if !quotaMayEvictHistory(now, now.Add(-2*historyQuotaFloor), 1) {
		t.Fatal("an old receipt may be reclaimed while over budget")
	}
	if quotaMayEvictHistory(now, now.Add(-2*historyQuotaFloor), 0) {
		t.Fatal("nothing is reclaimed within budget")
	}
	s := New(Config{OutboxDir: t.TempDir(), StorageLimitBytes: 10, SpoolRetention: 24 * time.Hour})
	defer s.Close()
	if err := os.MkdirAll(s.historyDir(), 0700); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{".meta", ".result"} {
		if err := os.WriteFile(filepath.Join(s.historyDir(), "fresh"+suffix), make([]byte, 50), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.enforceStorage(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.pruneHistory(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(s.historyDir())
	if err != nil || len(files) != 2 {
		t.Fatalf("fresh receipt evicted under overflow: %v %v", files, err)
	}
}
