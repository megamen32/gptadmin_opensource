package server

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/storagebudget"
)

// storageKeeper is the only one that walks the executor's files. A command, an
// audit line and a poll only say that something changed, so their cost does not
// depend on how much history is kept. A process without storageLoop, such as a
// detached worker, leaves the walk to the daemon.
type storageKeeper struct {
	changed chan struct{} // walk after the pause
	urgent  chan struct{} // walk now
	settled atomic.Bool   // the Hub has sent the limits to apply
	bytes   atomic.Int64
	spool   atomic.Int64
}

// storageIdle bounds how long expired history stays on an idle executor.
const storageIdle = time.Hour

// storagePause keeps the walks under two percent of the time, however slow the
// disk is and however many files there are.
func storagePause(took time.Duration) time.Duration {
	return min(max(50*took, time.Minute), storageIdle)
}

func raise(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default: // already asked for, or nobody walks here
	}
}

func (s *Server) storageChanged() { raise(s.storage.changed) }
func (s *Server) storageUrgent()  { raise(s.storage.urgent) }

// storageGrew reports new bytes that the quota may remove. They must not wait
// out the pause when they do not fit.
func (s *Server) storageGrew(size int64) {
	if limit := s.storageEffectiveLimit.Load(); s.storage.bytes.Add(size) > limit && limit > 0 {
		s.storageUrgent()
		return
	}
	s.storageChanged()
}

// keepStorage runs storageLoop for as long as this process serves commands. The
// returned function stops it and waits for the walk in progress.
func (s *Server) keepStorage(parent context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() { defer close(done); s.storageLoop(ctx) }()
	return func() { cancel(); <-done }
}

func (s *Server) storageLoop(ctx context.Context) {
	idle := time.NewTicker(storageIdle)
	defer idle.Stop()
	var next time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-idle.C:
		case <-s.storage.urgent:
		case <-s.storage.changed:
			select {
			case <-ctx.Done():
				return
			case <-s.storage.urgent:
			case <-time.After(time.Until(next)):
			}
		}
		select {
		case <-s.storage.changed: // the walk below sees this change
		default:
		}
		began := time.Now()
		if err := errors.Join(s.enforceStorage(ctx), s.pruneHistory(ctx, began)); err != nil && ctx.Err() == nil {
			log.Printf("executor storage cleanup: %v", err)
		}
		next = time.Now().Add(storagePause(time.Since(began)))
	}
}

func (s *Server) storageRoots() []string {
	roots := make([]string, 0, 4)
	for _, root := range []string{s.cfg.SpillDir, s.cfg.OutboxDir, s.cfg.AuditLog} {
		if strings.TrimSpace(root) != "" {
			roots = append(roots, root)
		}
	}
	if s.cfg.DefaultHome != "" || os.Getenv("SHELLMCP_FILE_BACKUP_ROOT") != "" || os.Getenv("GPTADMIN_FILE_BACKUP_ROOT") != "" {
		roots = append(roots, s.fileBackupRoot())
	}
	if s.cfg.DefaultHome != "" || os.Getenv("SHELLMCP_FILE_CHECKPOINT_ROOT") != "" || os.Getenv("GPTADMIN_FILE_CHECKPOINT_ROOT") != "" {
		roots = append(roots, s.fileCheckpointRoot())
	}
	return roots
}

// Spills may be referenced by a pending receipt or a delivered receipt still in
// Hub history. Without a reference index neither age nor budget proves them disposable.
func (s *Server) enforceStorage(ctx context.Context) error {
	keep := map[string]bool{}
	for _, path := range []string{s.cfg.SpillDir, s.cfg.OutboxDir, s.cfg.AuditLog} {
		if strings.TrimSpace(path) != "" {
			keep[path] = true
		}
	}
	var result storagebudget.Result
	var err error
	if limit := s.storageLimit.Load(); limit > 0 {
		result, err = storagebudget.EnforceRootsLimit(ctx, s.storageRoots(), limit, keep)
	} else {
		result, err = storagebudget.EnforceRoots(ctx, s.storageRoots(), keep)
	}
	if err != nil {
		return err
	}
	// Receipts kept aside lie beside the outbox: stored bytes all the same.
	stored := result.RemainingBytes
	if dead := outboxDeadDir(s.cfg.OutboxDir); s.cfg.OutboxDir != "" && !insideStorageRoots(dead, s.storageRoots()) {
		walkStorageBatched(dead, "", func(_ string, d os.DirEntry) {
			if info, err := d.Info(); err == nil {
				stored += info.Size()
			}
		})
	}
	s.storage.bytes.Store(stored)
	s.storage.spool.Store(spoolBytes(s.cfg.SpillDir, result.RootBytes))
	s.storageProtectedBytes.Store(result.ProtectedBytes)
	s.storageEffectiveLimit.Store(result.LimitBytes)
	previous := s.storageOverflowBytes.Swap(result.OverBudgetBytes)
	if result.OverBudgetBytes > 0 && previous != result.OverBudgetBytes {
		log.Printf("storage mandatory data retained: protected_bytes=%d remaining_bytes=%d limit_bytes=%d over_budget_bytes=%d", result.ProtectedBytes, result.RemainingBytes, result.LimitBytes, result.OverBudgetBytes)
	}
	return nil
}

func spoolBytes(spill string, roots map[string]int64) int64 {
	abs, err := filepath.Abs(spill)
	if spill == "" || err != nil {
		return 0
	}
	for root, size := range roots {
		if insideStorageRoots(abs, []string{root}) {
			return size
		}
	}
	return 0
}

type shellStorageStats struct {
	StorageBytes        int64
	SpoolBytes          int64
	OutboxDepth         int
	OutboxDrainPending  int
	OutboxRetryAttempts int
	OutboxDeadDepth     int
}

// storageStats takes the bytes from the last walk and looks at the outbox now:
// a drain waits for its receipts. History is not among them.
func (s *Server) storageStats() shellStorageStats {
	stats := shellStorageStats{StorageBytes: s.storage.bytes.Load(), SpoolBytes: s.storage.spool.Load()}
	outbox, err := filepath.Abs(s.cfg.OutboxDir)
	if s.cfg.OutboxDir == "" || err != nil {
		return stats
	}
	now := time.Now()
	walkStorageBatched(outbox, filepath.Join(outbox, "history"), func(path string, d os.DirEntry) {
		if !strings.HasSuffix(path, ".json") {
			return
		}
		info, err := d.Info()
		if err != nil {
			return
		}
		stats.OutboxDepth++
		attempts, _, _ := outboxSchedule(path)
		stats.OutboxRetryAttempts += attempts
		// Only an entry the flush loop picks up can deliver. A file of another
		// name or in a subdirectory is not a receipt of this executor, and one
		// it cannot deliver is evidence that must not hold a drain.
		if id, ok := outboxEntryID(d.Name(), d.Type()); ok && filepath.Dir(path) == outbox {
			// The same key the flush loop uses, whatever the form of the outbox path.
			own := s.outboxOwnReceipt(filepath.Join(s.cfg.OutboxDir, d.Name()), id, info)
			if outboxHoldsDrain(attempts, now.Sub(info.ModTime()), own) {
				stats.OutboxDrainPending++
			}
		}
	})
	walkStorageBatched(outboxDeadDir(s.cfg.OutboxDir), "", func(path string, d os.DirEntry) {
		if d.Type().IsRegular() && strings.HasSuffix(path, ".json") && filepath.Dir(path) == outboxDeadDir(s.cfg.OutboxDir) {
			stats.OutboxDeadDepth++
		}
	})
	return stats
}

func walkStorageBatched(root, skip string, visit func(string, os.DirEntry)) {
	f, err := os.Open(root)
	if err != nil {
		return
	}
	defer f.Close()
	for {
		entries, e := f.ReadDir(128)
		for _, entry := range entries {
			path := filepath.Join(root, entry.Name())
			if entry.IsDir() && path == skip {
				continue
			}
			if entry.IsDir() {
				walkStorageBatched(path, skip, visit)
			} else {
				visit(path, entry)
			}
		}
		if e != nil {
			return
		}
	}
}
