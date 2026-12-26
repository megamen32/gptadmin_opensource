package hub

import (
	"context"
	"log"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/logrotate"
)

// The Hub audit is the record of who called what. A full file is compressed in
// the background, and the oldest compressed parts go when they do not fit.
const (
	auditRotationInterval = 10 * time.Minute
	auditSegmentBytes     = 32 << 20
	// auditPackRate reads the old text no faster, so that a slow disk is free
	// for commands.
	auditPackRate = 1 << 20
)

func (s *Server) auditRotationLoop() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-s.taskRuntimeStop:
			cancel()
		case <-ctx.Done():
		}
	}()
	ticker := time.NewTicker(auditRotationInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.rotateAudit(ctx, time.Now()); err != nil && ctx.Err() == nil {
				log.Printf("audit rotation: %v", err)
			}
		}
	}
}

// rotateAudit carries the newest part over, so that the recent history reads
// the same before and after.
func (s *Server) rotateAudit(ctx context.Context, now time.Time) error {
	path := s.auditStatePath()
	if path == "" {
		return nil
	}
	_, err := logrotate.Rotate(path, now, logrotate.Options{Segment: auditSegmentBytes, Tail: auditHistoryReadBytes, Swap: func(replace func() error) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		return withStateFileLock(path, replace)
	}})
	if err != nil {
		return err
	}
	s.mu.Lock()
	keep := int64(s.hubSettingIntLocked("audit_history_max_mb")) << 20
	s.mu.Unlock()
	return logrotate.Compact(ctx, path, now, keep, auditPackRate)
}
