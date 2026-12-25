package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"sync/atomic"
	"time"
)

// orderedMirror is the observer view this Hub applied last. The status file
// carries the same view to other processes, but a slow disk delays that file,
// not the observer, so this Hub's own admission must not wait for it.
type orderedMirror struct {
	held atomic.Pointer[heldView]
}

type heldView struct {
	raw []byte
	at  time.Time
}

func (m *orderedMirror) hold(raw []byte, at time.Time) { m.held.Store(&heldView{raw, at}) }

func (m *orderedMirror) fresh(now time.Time) []byte {
	if held := m.held.Load(); held != nil && now.Sub(held.at) <= orderedStatusFreshness {
		return held.raw
	}
	return nil
}

// publicationDue decides whether the status file needs the view: it changed,
// or the file must prove again that the observer is alive.
func publicationDue(view, published []byte, publishedAt, now time.Time, refresh time.Duration) bool {
	return !bytes.Equal(view, published) || now.Sub(publishedAt) >= refresh
}

// mirrorOrderedStatus keeps the status-file contract while the daemon is the
// only observer: the hub republishes the view it applies. It polls the daemon
// on interval and rewrites an unchanged view once refresh has elapsed. An
// unreachable daemon leaves the last document in place. One write may be in
// flight; a blocked one never delays the next observation.
func (s *Server) mirrorOrderedStatus(ctx context.Context, interval, refresh time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	type publication struct {
		raw []byte
		at  time.Time
	}
	var last publication
	var writing bool
	written := make(chan publication, 1)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.taskRuntimeStop:
			return
		case done := <-written:
			writing = false
			if done.raw != nil {
				last = done
			}
			continue
		case <-ticker.C:
		}
		raw, err := s.orderedDaemonView(ctx)
		if err != nil {
			continue
		}
		now := time.Now()
		s.ordered.mirror.hold(raw, now)
		if writing || !publicationDue(raw, last.raw, last.at, now, refresh) {
			continue
		}
		writing = true
		go func() {
			if writeOrderedStatus(s.ordered.statusFile, raw) != nil {
				raw = nil
			}
			written <- publication{raw, time.Now()}
		}()
	}
}

// mirroredView is the view this Hub applied last, or the fresh status file of
// an observer that runs outside it.
func (o *orderedControl) mirroredView() ([]byte, bool) {
	if raw := o.mirror.fresh(time.Now()); raw != nil {
		return raw, true
	}
	info, err := os.Stat(o.statusFile)
	if err != nil || time.Since(info.ModTime()) > orderedStatusFreshness {
		return nil, false
	}
	raw, err := os.ReadFile(o.statusFile)
	return raw, err == nil
}

func decodeRoleView(raw []byte) (meshRoleView, error) {
	var view meshRoleView
	err := json.Unmarshal(raw, &view)
	return view, err
}
