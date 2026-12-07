package server

import (
	"context"
	"time"
)

// A long poll takes at most the queue timeout plus the 90 s HTTP deadline.
// Polling that stops starting new requests for this long is stuck (a wedged
// gate, a hung job start); the process exits and launchd/systemd restart it.
const queueStallLimit = 10 * time.Minute

// queueStalled is the pure watchdog rule. Draining stops polling on purpose,
// so it gets a longer allowance before it too counts as stuck.
func queueStalled(lastBeat, now time.Time, draining bool) bool {
	limit := queueStallLimit
	if draining {
		limit = 3 * queueStallLimit
	}
	return now.Sub(lastBeat) > limit
}

func (s *Server) queueWatchdog(ctx context.Context, onStall func()) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.callbackMu.Lock()
			draining, closed := s.queueDraining, s.callbackClosed
			s.callbackMu.Unlock()
			if closed {
				return
			}
			if queueStalled(time.Unix(s.queueLoopBeat.Load(), 0), now, draining) {
				onStall()
				return
			}
		}
	}
}
