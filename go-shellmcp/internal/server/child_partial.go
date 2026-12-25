package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
	"github.com/megamen32/gptadmin/go-shellmcp/partialwire"
)

const defaultPartialBytes = 64 << 10

// reportPartial forwards the partial answers of this call to the Hub that
// waits for it, at most once per interval.
func (s *Server) reportPartial(ctx context.Context, job string) (context.Context, func()) {
	if job == "" || s.hub == nil || s.cfg.PartialInterval <= 0 || s.cfg.PartialBytes <= 0 {
		return ctx, func() {}
	}
	var mu sync.Mutex
	var pending partialwire.Batch
	wake := make(chan struct{}, 1)
	reporting, stop := context.WithCancel(ctx)
	send := func(part partialwire.Part) {
		mu.Lock()
		pending.Add(part, s.cfg.PartialBytes)
		mu.Unlock()
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	var running sync.WaitGroup
	running.Go(func() {
		for {
			select {
			case <-reporting.Done():
				return
			case <-wake:
			}
			mu.Lock()
			batch := pending
			pending = partialwire.Batch{}
			mu.Unlock()
			if len(batch.Parts) > 0 {
				post, cancel := context.WithTimeout(reporting, 5*time.Second)
				err := s.hub.PostPartial(post, s.cfg.Name, job, batch)
				cancel()
				var refused *hub.HTTPError
				if errors.As(err, &refused) && refused.StatusCode < 500 {
					// A Hub of the previous version, or a call that has ended.
					return
				}
			}
			if sleepContext(reporting, s.cfg.PartialInterval) != nil {
				return
			}
		}
	})
	// The result follows at once and holds everything, so what is still
	// pending is dropped and nothing can arrive after it.
	return mcpclient.WithProgress(ctx, send), func() { stop(); running.Wait() }
}
