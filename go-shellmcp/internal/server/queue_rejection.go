package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

var errQueueRejectionUnavailable = errors.New("invalid queue entry refusal unavailable")

func (s *Server) rejectInvalidQueueEnvironment(ctx context.Context, q hub.QueueJob) error {
	if !safeReceiptID(q.ID) {
		return errQueueRejectionUnavailable
	}
	if q.DurableOffer {
		// Do not accept a malformed offer. The Hub independently validates and
		// persists its refusal before acknowledging this reason-specific event.
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return s.hub.RefuseInvalidQueueEnv(ctx, s.cfg.Name, q.ID)
	}
	if q.OperationID != "" || s.cfg.OutboxDir == "" {
		return errQueueRejectionUnavailable
	}
	s.callbackMu.Lock()
	if _, active := s.callbackCancels[q.ID]; active {
		s.callbackMu.Unlock()
		return errQueueRejectionUnavailable
	}
	_, done, ok := s.beginCallbackLocked(q.ID, true)
	s.callbackMu.Unlock()
	if !ok {
		return errQueueRejectionUnavailable
	}
	defer done()
	// Do not replace an existing result, including one recovered after restart.
	if _, err := os.Lstat(filepath.Join(s.cfg.OutboxDir, q.ID+".json")); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return errQueueRejectionUnavailable
	}
	return s.storeProtectedOutbox(hub.TaskResult{ID: q.ID, Error: map[string]any{
		"code": "queue_invalid_env", "message": "queue entry rejected: environment values must be strings", "executed": false,
	}})
}
