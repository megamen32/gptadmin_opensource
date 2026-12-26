package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
)

func (s *Server) filterOutput(v any, jobID string) (any, error) {
	if s.cfg.OutputFilter == nil || v == nil {
		return v, nil
	}
	_, filter, err := s.cfg.OutputFilter(jobID)
	if err != nil {
		return nil, err
	}
	if filter == nil {
		return v, nil
	}
	return filter(v)
}

// SetLocalReceiptHandler binds the embedded executor to its own Hub without
// sending result acknowledgements through the listener during handoff.
func (s *Server) SetLocalReceiptHandler(handler http.Handler) {
	if s.hub != nil {
		s.hub.LocalReceipt = handler
	}
}

// SetLocalQueueHandler is installed before polling on a socket-activated Node.
func (s *Server) SetLocalQueueHandler(handler http.Handler) {
	s.hub.LocalQueue = handler
}

// SetLocalCatalogSink connects the embedded executor before its heartbeat loop starts.
func (s *Server) SetLocalCatalogSink(sink func([]map[string]any)) {
	s.localCatalogSink = sink
	sink(s.mcpAgentsForCapabilities())
}

// LocalIdentity returns public enrollment fields; private keys never leave the
// executor. A combined node must fail startup if identity loading failed.
func (s *Server) LocalIdentity() (string, map[string]string, error) {
	if s.identity == nil {
		return "", nil, fmt.Errorf("local executor identity unavailable")
	}
	return s.identity.Name, map[string]string{
		"server_id":   s.identity.ServerID,
		"public_key":  s.identity.PublicKey,
		"fingerprint": s.identity.Fingerprint,
	}, nil
}

func (s *Server) beginCallback(id string, acceptedPoll bool) (context.Context, func(), bool) {
	s.callbackMu.Lock()
	defer s.callbackMu.Unlock()
	return s.beginCallbackLocked(id, acceptedPoll)
}

func (s *Server) beginCallbackLocked(id string, acceptedPoll bool) (context.Context, func(), bool) {
	if s.callbackClosed || (s.queueDraining && !acceptedPoll) {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.callbackWG.Add(1)
	s.callbackCancels[id] = cancel
	if s.callbackCancelled[id] {
		cancel()
	}
	delete(s.callbackCancelled, id)
	return ctx, func() {
		cancel()
		s.callbackMu.Lock()
		delete(s.callbackCancels, id)
		s.callbackMu.Unlock()
		s.callbackWG.Done()
	}, true
}

// StopCallbacks fences new callbacks and waits for durable results before
// the node closes its local router. With ShutdownGrace set (planned stops),
// already-running commands may finish inside the grace window; only the
// stragglers are cancelled. The legacy behavior (no grace) cancels at once.
func (s *Server) StopCallbacks() {
	s.callbackMu.Lock()
	if !s.callbackClosed {
		// Commands in a separate worker go on without this process.
		close(s.callbackStopping)
	}
	s.callbackClosed = true
	grace := s.cfg.ShutdownGrace
	if grace <= 0 {
		s.stopCallbacksLocked()
	}
	s.callbackMu.Unlock()
	if grace > 0 {
		finished := make(chan struct{})
		go func() {
			s.callbackWG.Wait()
			close(finished)
		}()
		select {
		case <-finished:
		case <-time.After(grace):
			s.callbackMu.Lock()
			s.stopCallbacksLocked()
			s.callbackMu.Unlock()
		}
	}
	s.callbackWG.Wait()
}

func (s *Server) stopCallbacksLocked() {
	if pending := s.pendingClaim; pending != nil {
		pending.stop()
	}
	for _, cancel := range s.callbackCancels {
		cancel()
	}
}

func (s *Server) callbackResultContext() (context.Context, context.CancelFunc) {
	if s.cfg.DisableSelfUpdate {
		return context.WithTimeout(context.Background(), 5*time.Second)
	}
	return context.WithCancel(context.Background())
}

// ActiveCallbacks reports the executor callbacks a planned stop waits for. One
// that only follows a separate command worker does not count: the command goes
// on without this process, and its successor delivers the answer.
func (s *Server) ActiveCallbacks() int {
	s.callbackMu.Lock()
	defer s.callbackMu.Unlock()
	return len(s.callbackCancels) - len(s.callbackDetached) + s.queuePollsInFlight
}

// DetachedCommands names the commands that run in a separate worker now, those
// of a previous daemon included.
func (s *Server) DetachedCommands() map[string]bool {
	found := map[string]bool{}
	s.callbackMu.Lock()
	for id := range s.callbackDetached {
		found[id] = true
	}
	s.callbackMu.Unlock()
	s.detachedPending.Range(func(id, _ any) bool {
		found[id.(string)] = true
		return true
	})
	return found
}

// followDetachedCallback marks a registered callback until the returned call.
func (s *Server) followDetachedCallback(id string) func() {
	s.callbackMu.Lock()
	defer s.callbackMu.Unlock()
	if s.callbackCancels[id] == nil {
		return func() {}
	}
	s.callbackDetached[id] = true
	return func() {
		s.callbackMu.Lock()
		delete(s.callbackDetached, id)
		s.callbackMu.Unlock()
	}
}

// DirectChildTools reads a child MCP schema without enqueueing a ShellMCP
// callback or durable GPTAdmin Job. The caller (Hub) authorizes the target and
// connection; mcpChildTools still validates the child's generation/scope and
// enforces its tool allowlist.
func (s *Server) DirectChildTools(ctx context.Context, args map[string]any) (map[string]any, error) {
	result, err := s.mcpChildTools(ctx, args)
	if err != nil && mcpclient.FailedCatalogScope(err) {
		ref, _ := args["ref"].(string)
		if scope, e := childConnectionScope(args); e == nil && scope != "" && s.childMCP.CanRetryScopeClose(ref, scope) {
			if s.childMCP.CloseScope(ref, scope) == nil {
				return nil, closedCatalogError{err}
			}
		}
	}
	return result, err
}

type closedCatalogError struct{ error }

func (e closedCatalogError) Unwrap() error     { return e.error }
func (closedCatalogError) CatalogScopeClosed() {}

// OutboxPending reports the undelivered outbox entries a drain still waits
// for. A receipt stops counting once it has had outboxGiveUpAttempts failed
// deliveries or its file is outboxGiveUpAge old. A receipt that keeps failing
// stays in the outbox (the metrics publish it in outbox_depth) and keeps its
// retry schedule, so it no longer holds the stop. An entry the flush loop
// cannot pick up, or one that is not this executor's receipt, never counts.
func (s *Server) OutboxPending() int {
	return s.storageStats().OutboxDrainPending
}

// SetQueueDraining closes poll admission under the same lock used to count
// polls, so accepted responses remain visible until their callback is reserved.
func (s *Server) SetQueueDraining(draining bool) {
	s.callbackMu.Lock()
	s.queueDraining = draining
	if !draining {
		s.queueDrainPending = false
	}
	s.callbackMu.Unlock()
}

// SetQueueDrainPending permits polling for already admitted work while
// direct callbacks remain fenced. Each poll remains visible to drain.
func (s *Server) SetQueueDrainPending(pending bool) {
	s.callbackMu.Lock()
	s.queueDrainPending = s.queueDraining && pending
	s.callbackMu.Unlock()
}

func (s *Server) beginQueuePoll() bool {
	s.callbackMu.Lock()
	defer s.callbackMu.Unlock()
	if (s.queueDraining && !s.queueDrainPending) || s.callbackClosed {
		return false
	}
	s.queuePollsInFlight++
	return true
}
func (s *Server) endQueuePoll() {
	s.callbackMu.Lock()
	defer s.callbackMu.Unlock()
	s.queuePollsInFlight--
}
