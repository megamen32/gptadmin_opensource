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
	"github.com/megamen32/gptadmin/go-shellmcp/logrotate"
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

	historyOver atomic.Int64 // history above its room, for pruneHistory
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
		if err := errors.Join(s.pruneOutput(ctx, began), s.enforceStorage(ctx), s.pruneHistory(ctx, began), s.pruneAudit(ctx, began)); err != nil && ctx.Err() == nil {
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

// enforceStorage measures the executor's files and reclaims file copies that do
// not fit; pruneHistory then reclaims receipts by historyOver. Pending receipts
// stay. Output files go by age in pruneOutput, the audit by size in pruneAudit.
func (s *Server) enforceStorage(ctx context.Context) error {
	limit, err := s.storageAllowance()
	if err != nil {
		return err
	}
	use, err := s.measureStorage(ctx)
	if err != nil {
		return err
	}
	if room := use.copiesRoom(limit); use.copies > room {
		err = s.reclaimCopies(room)
		again, measureErr := s.measureStorage(ctx)
		if measureErr != nil {
			return errors.Join(err, measureErr)
		}
		use = again
	}
	total := use.mandatory + use.history + use.copies
	over := max(total-limit, 0)
	// Receipts kept aside lie beside the outbox: stored bytes all the same.
	stored := total
	if dead := outboxDeadDir(s.cfg.OutboxDir); s.cfg.OutboxDir != "" && !insideStorageRoots(dead, s.storageRoots()) {
		walkStorageBatched(dead, "", func(_ string, d os.DirEntry) {
			if info, err := d.Info(); err == nil {
				stored += info.Size()
			}
		})
	}
	s.storage.bytes.Store(stored)
	s.storage.spool.Store(use.spool)
	s.storage.historyOver.Store(max(use.history-use.historyRoom(limit), 0))
	s.storageProtectedBytes.Store(total - use.copies)
	s.storageEffectiveLimit.Store(limit)
	if previous := s.storageOverflowBytes.Swap(over); over > 0 && previous != over {
		log.Printf("storage mandatory data retained: protected_bytes=%d remaining_bytes=%d limit_bytes=%d over_budget_bytes=%d", total-use.copies, total, limit, over)
	}
	return err
}

// storageAllowance is the limit set by the Hub, or a share of the disk.
func (s *Server) storageAllowance() (int64, error) {
	if limit := s.storageLimit.Load(); limit > 0 {
		return limit, nil
	}
	return storagebudget.RootsLimit(s.storageRoots())
}

// limitsKnown is false until the Hub has sent its limits: an answer or an audit
// that the owner chose to keep longer must not go by the defaults.
func (s *Server) limitsKnown() bool { return s.cfg.HubURL == "" || s.storage.settled.Load() }

// storageUse is what the executor's files take, by who may remove them.
type storageUse struct {
	mandatory, history, copies int64
	spool                      int64 // everything below the spill directory
}

// File copies and history each keep a share of the limit that mandatory data
// cannot take: a large audit used to erase every backup and leave one hour of
// answers. Above its share a kind uses only what is free, and history yields to
// copies first: a lost backup cannot be made again.
func (u storageUse) copiesRoom(limit int64) int64 {
	return max(limit-u.mandatory-min(u.history, historyShare(limit)), limit/5)
}

func (u storageUse) historyRoom(limit int64) int64 {
	return max(limit-u.mandatory-u.copies, historyShare(limit))
}

func historyShare(limit int64) int64 { return 2 * limit / 5 }

func (s *Server) measureStorage(ctx context.Context) (use storageUse, err error) {
	history := ""
	if s.cfg.OutboxDir != "" {
		history = s.historyDir()
	}
	bytes, err := storagebudget.Measure(ctx, append(s.storageRoots(), history))
	for root, size := range bytes {
		switch {
		case insideStorageRoots(root, []string{absolute(history)}):
			use.history += size
		case insideStorageRoots(root, []string{absolute(s.fileBackupRoot()), absolute(s.fileCheckpointRoot())}):
			use.copies += size
		default:
			use.mandatory += size
		}
		if s.cfg.SpillDir != "" && insideStorageRoots(root, []string{absolute(s.cfg.SpillDir)}) {
			use.spool += size
		}
	}
	if s.cfg.AuditLog != "" {
		use.mandatory += logrotate.Bytes(s.cfg.AuditLog)
	}
	return use, err
}

func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil && path != "" {
		return abs
	}
	return "\x00" // no root is inside an unset directory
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
