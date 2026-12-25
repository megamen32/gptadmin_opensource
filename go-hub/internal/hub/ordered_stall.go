package hub

import (
	"context"
	"sync/atomic"
	"time"
)

const (
	// orderedStatePatience is how long the coordinator may be unable to touch
	// its state and still be offered to its peers. A loaded disk delays one
	// commit for seconds, a stopped one holds every request that reaches it.
	orderedStatePatience = 5 * time.Second
	stateLockInterval    = 100 * time.Millisecond
	// stateLockGrace is an ordinary wait, not worth holding a request back.
	stateLockGrace = 250 * time.Millisecond
)

// lockWatch knows since when the state locks could not be taken.
type lockWatch struct {
	since atomic.Pointer[time.Time]
}

func (w *lockWatch) waited(now time.Time) time.Duration {
	if since := w.since.Load(); since != nil {
		return now.Sub(*since)
	}
	return 0
}

func (w *lockWatch) stalled(now time.Time) bool { return w.waited(now) > orderedStatePatience }

// watch takes the locks in turn, forever. The attempt that does not come back
// is the measurement, so at most one goroutine waits for a stopped disk.
func (w *lockWatch) watch(ctx context.Context, interval time.Duration, take func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		started := time.Now()
		w.since.Store(&started)
		take()
		w.since.Store(nil)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// takeStateLocks visits the locks that are held across a disk write and that
// an ordinary request needs.
func (s *Server) takeStateLocks() {
	if s.ordered != nil {
		s.ordered.Settle()
	}
	s.authMu.RLock()
	s.authMu.RUnlock() //nolint:staticcheck // only whether it can be taken matters
	s.mu.Lock()
	s.mu.Unlock() //nolint:staticcheck
}

// writableDestination is the last check before a routed request runs here. It
// uses only finished authority, so it outlasts a commit instead of refusing.
// Nothing has run yet: a request that would only wait for a stopped disk is
// refused while the caller can still repeat it.
func (s *Server) writableDestination(ctx context.Context) bool {
	if s.requireSequencePromotion() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, orderedStatePatience)
	defer cancel()
	for s.stateLocks.waited(time.Now()) > stateLockGrace {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(10 * time.Millisecond):
		}
	}
	observation, _ := s.localAdmission(ctx)
	return observation.Writable
}
