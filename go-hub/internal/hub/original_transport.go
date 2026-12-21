package hub

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
	"github.com/megamen32/gptadmin/go-shellmcp/sdk/operation/transport"
)

// At most one in-flight frame per configured executor. The existing task
// store owns all scheduling and recovery; active is only a worker guard.
type originalSender struct {
	route   transport.Route
	timeout time.Duration
	active  bool // guarded by Server.mu
}

func (s *Server) startOriginalSenderLocked(name string) {
	sender := s.originalSenders[name]
	if sender == nil || sender.active || s.stoppingPolls || s.taskRuntimeClosed {
		return
	}
	sender.active = true
	go s.sendOriginals(name, sender)
}

func (s *Server) resumeOriginalSendersLocked() {
	if len(s.originalSenders) == 0 || !s.servesExecutorQueues() {
		return
	}
	for _, j := range s.shellJobs {
		if j != nil && j.Status == "queued" && j.StartedAt == 0 && (j.originalPush || j.quorumPendingUnmaterialized && j.sequenceAdmissionSelector != "") {
			s.startOriginalSenderLocked(j.Server)
		}
	}
}

// The authenticated original service has a fixed wire contract, including
// sealed output. Never grant it the local poller's unfiltered output path.
func originalOfferRequest(ctx context.Context) *http.Request {
	q := url.Values{}
	for _, key := range []string{operationwire.Capability, operationwire.OriginalCommandCapability, "durable_accept", "receipt_redaction", "protected_output", "sealed_output"} {
		q.Set(key, "1")
	}
	return (&http.Request{URL: &url.URL{RawQuery: q.Encode()}}).WithContext(ctx)
}

func (s *Server) originalRouteAllowedLocked(job *shellJob, route transport.Route) bool {
	target := "shell:" + job.Server
	if !job.originalPush || job.Status != "queued" || job.StartedAt != 0 || job.DoneAt != 0 || job.Revision <= 0 ||
		job.ApprovalID != "" || job.CancelPending || job.ReceiptTarget != target || job.sequenceAdmissionSelector == "" ||
		s.taskOwner == nil || job.OwnerID != s.taskOwner.id || job.quorumPendingUnmaterialized || s.taskStatePath() == "" {
		return false
	}
	agent := s.agents[target]
	if agent == nil || agent.Status == "disabled" || agent.Status == "awaiting_approval" || !truthyAny(agent.Meta["approved"]) {
		return false
	}
	if job.LocalExecutor != nil {
		pin := s.localShellIdentityLocked(target)
		if pin == nil || *pin != *job.LocalExecutor || pin.ID != route.Executor {
			return false
		}
	}
	// encodeShellQueueJobLocked independently binds this signed ID to the
	// current physical enrollment, caller, selector and operation digest.
	input, _, err := decodeSignedInput(job.originalCommand)
	return err == nil && input.executor == route.Executor
}

func (s *Server) leaseOriginalLocked(ctx context.Context, name string, sender *originalSender) (string, []byte, error) {
	if s.taskRuntimeClosed || s.stoppingPolls || !s.servesExecutorQueues() || s.requireSequenceQueue() != nil {
		return "", nil, nil
	}
	for _, id := range s.shellQueues[name] {
		job := s.shellJobs[id]
		if job == nil || !job.originalPush || job.Status != "queued" {
			continue
		}
		if err := s.refreshTaskRecordsLocked(id); err != nil {
			return "", nil, err
		}
		if job.Server != name || !s.originalRouteAllowedLocked(job, sender.route) {
			continue
		}
		if expired, err := s.expireQueuedRequestLocked(id, job.CreatedAt); err != nil {
			return "", nil, err
		} else if expired {
			continue
		}
		if !s.localShellDeliveryFencedLocked(job) {
			if err := s.verifyOwnerDispatch(ctx); err != nil {
				return "", nil, err
			}
		} else if !s.localShellEligibleLocked("shell:" + name) {
			continue
		}
		r := originalOfferRequest(ctx)
		offer, err := s.encodeShellQueueJobLocked(job, r)
		if err != nil {
			return "", nil, err
		}
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		// The revision-checked running transition also commits vault audit
		// capacity. It removes sealed pending input before either write path.
		before := job.Revision
		if err := s.leaseShellQueueJobLocked(job); err != nil {
			return "", nil, err
		}
		if job.Revision <= before {
			return "", nil, errTaskConflict
		}
		s.shellQueues[name] = slices.DeleteFunc(s.shellQueues[name], func(v string) bool { return v == id })
		s.forwardVaultUseLocked(r, job)
		s.protectIssuedShellLocked(r, job)
		if job.Status != "running" || s.taskRuntimeClosed || s.stoppingPolls || !s.servesExecutorQueues() || s.requireSequenceQueue() != nil {
			return "", nil, nil
		}
		return id, offer, nil
	}
	return "", nil, nil
}

func (s *Server) sendOriginals(name string, sender *originalSender) {
	s.mu.Lock()
	defer func() { sender.active = false; s.mu.Unlock() }()
	if s.taskRuntimeClosed || s.stoppingPolls || !s.servesExecutorQueues() || s.requireSequenceQueue() != nil {
		return
	}
	for _, j := range s.shellJobs {
		if j == nil || j.Server != name || !j.quorumPendingUnmaterialized || j.sequenceAdmissionSelector == "" || j.Status != "queued" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), sender.timeout)
		err := s.recoverQuorumPendingShellLocked(ctx, name)
		cancel()
		if err != nil {
			log.Printf("original queue recovery failed: %v", err)
			return
		}
		break
	}
	for {
		ctx, cancel := context.WithTimeout(context.Background(), sender.timeout)
		id, offer, err := s.leaseOriginalLocked(ctx, name, sender)
		if id == "" {
			cancel()
			if err != nil {
				log.Printf("original lease unavailable: %v", err)
			}
			return
		}
		// The receiver calls /accept before replying. No Hub lock may be
		// held here; a terminal receipt can even arrive ahead of the ACK.
		s.mu.Unlock()
		err = sender.route.Deliver(ctx, offer)
		cancel()
		s.mu.Lock()
		s.recordOriginalDeliveryLocked(id, err)
	}
}

func (s *Server) recordOriginalDeliveryLocked(id string, err error) {
	if s.taskRuntimeClosed {
		return
	}
	if err == nil {
		s.addAuditLocked("original_admitted", map[string]any{"job_id": id})
		return
	}
	// Only explicitly pre-write errors prove non-delivery. ErrUnknown and
	// future unclassified errors leave the original running receipt intact.
	if errors.Is(err, transport.ErrUnknown) || !(errors.Is(err, transport.ErrRoute) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		s.addAuditLocked("original_delivery_unknown", map[string]any{"job_id": id})
		return
	}
	if err := s.refreshTaskRecordsLocked(id); err != nil {
		log.Printf("original receipt unavailable: %v", err)
		return
	}
	if j := s.shellJobs[id]; j == nil || j.Status != "running" || j.Caller == nil || j.Caller.Process != nil {
		return
	}
	change := s.beginTaskMutationLocked(id)
	s.finishTaskRecordsLocked(id, "failed", map[string]any{"code": "original_route_unavailable", "message": "original could not be sent to its configured executor", "executed": false})
	if err := change.commit(); err != nil {
		log.Printf("original route failure commit failed: %v", err)
		return
	}
	s.cond.Broadcast()
}
