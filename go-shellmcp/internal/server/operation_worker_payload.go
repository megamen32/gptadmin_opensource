//go:build linux || darwin

package server

import (
	"context"
	"crypto/cipher"
	"crypto/ecdh"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

// The detached body uses the ordinary audited ShellMCP executor. A request that
// needs something only the daemon holds stays on the existing path.
func (s *Server) validateDetachedWorkerPayload(req shell.Request) error {
	if s.sshClient != nil || s.cfg.sshConfigured() || req.OnStarted != nil || req.MaskChunk != nil ||
		s.cfg.LogLimit <= 0 || s.cfg.LogLimit > receiptredaction.MaxSealedStream || req.Timeout < 0 {
		return errors.New("request requires the existing executor path")
	}
	if len(req.OutputKey) != 0 {
		if _, err := ecdh.X25519().NewPublicKey(req.OutputKey); err != nil {
			return errors.New("invalid worker output key")
		}
	}
	return shell.ValidateCommandSpec(req)
}

// executeDetachedWorker is the worker-side body, not a launch or authorization
// entry point. Its caller must first verify an authenticated, already-approved
// launch bound to this run identity. The durable first-writer claim precedes
// execution. A duplicate, failed or ambiguous claim must never run the effect.
func (s *Server) executeDetachedWorker(ctx context.Context, root *os.Root, id workerRunIdentity, req shell.Request, origin map[string]any) error {
	if err := s.validateDetachedWorkerPayload(req); err != nil {
		return err
	}
	lease, err := lockDetachedWorker(ctx, root)
	if err != nil {
		return err
	}
	defer lease.Close()
	a, err := s.handoffCipher()
	if err != nil {
		return err
	}
	if err = commitDetachedWorkerClaim(root, a, id); err != nil {
		return err
	}
	ctx, stop := detachedWorkerCancellation(ctx, root, a, id)
	defer stop()
	var result hub.TaskResult
	if ctx.Err() != nil {
		result = operationFailure(hub.TaskResult{ID: id.Job}, "cancelled")
	} else {
		req.Background = true
		req.OnStarted = func(pid int) error {
			s.commitDetachedWorkerStart(root, a, id, pid)
			return nil
		}
		result = s.protectReceipt(s.runCallbackJob(withExecutionTask(ctx, id.Job, req.TraceID, origin), id.Job, req))
	}
	result.OperationID = id.Operation
	var local *workerLocalOutput
	if raw, ok := result.Result.(shell.Result); ok && req.SealedSpill != nil {
		local = &workerLocalOutput{Result: raw, Streams: raw.ProtectedStreams}
		// A build that does not know Local reads this instead of raw output.
		result.Result = nil
		result.Error = operationFailure(hub.TaskResult{}, "operation_completed_result_unavailable").Error
	}
	payload, err := encodeWorkerTerminal(result, local, workerResultFrame.limit()-a.NonceSize()-a.Overhead())
	if err != nil {
		return err
	}
	defer clear(payload)
	terminal, err := sealWorkerFrame(a, workerResultFrame, id, payload)
	if err != nil {
		return err
	}
	return commitWorkerFrame(root, "result.sealed", terminal)
}

func (s *Server) readDetachedWorkerTerminal(root *os.Root, id workerRunIdentity) (workerTerminalPayload, error) {
	var p workerTerminalPayload
	a, err := s.handoffCipher()
	if err != nil {
		return p, err
	}
	frame, err := readWorkerFrame(root, "result.sealed")
	if err != nil {
		return p, err
	}
	raw, err := openWorkerFrame(a, workerResultFrame, id, frame)
	if err != nil {
		return p, err
	}
	defer clear(raw)
	if err = json.Unmarshal(raw, &p); err != nil {
		return p, err
	}
	if p.Receipt.ID != id.Job || p.Receipt.OperationID != id.Operation {
		return workerTerminalPayload{}, errors.New("detached worker receipt does not match job")
	}
	if p.Local != nil {
		p.Receipt.Result, p.Receipt.Error, p.Receipt.RedactionVersion = nil, nil, 0
		p.Receipt = s.openLocalOutput(root, a, id, p.Receipt, *p.Local)
		p.Local = nil
	}
	return p, nil
}

// encodeWorkerTerminal keeps the most complete result that fits its record. A
// result that does not fit is still a finished command, never an unknown one.
func encodeWorkerTerminal(result hub.TaskResult, local *workerLocalOutput, limit int) ([]byte, error) {
	plain, err := json.Marshal(result.Portable)
	if err != nil {
		return nil, err
	}
	if result.Portable == nil {
		plain = nil
	}
	result.Portable = nil
	unavailable := operationFailure(hub.TaskResult{ID: result.ID, OperationID: result.OperationID, TraceID: result.TraceID, TraceParent: result.TraceParent, Process: result.Process}, "operation_completed_result_unavailable")
	for _, candidate := range []workerTerminalPayload{{Receipt: result, Plain: plain, Local: local}, {Receipt: result}, {Receipt: unavailable}} {
		raw, err := json.Marshal(candidate)
		if err != nil {
			return nil, err
		}
		if len(raw) <= limit {
			return raw, nil
		}
		clear(raw)
	}
	return nil, errors.New("detached worker receipt exceeds its budget")
}

type detachedWorkerStart struct{ Process hub.LaunchProcess }

// The child PID is progress only: it is never evidence of an outcome.
func (s *Server) commitDetachedWorkerStart(root *os.Root, a cipher.AEAD, actual workerRunIdentity, pid int) {
	actual.Invocation = ""
	raw, err := json.Marshal(detachedWorkerStart{hub.LaunchProcess{PID: pid, StartedAt: time.Now().UnixMilli()}})
	if err != nil {
		return
	}
	if frame, err := sealWorkerFrame(a, workerStartFrame, actual, raw); err == nil {
		_ = commitWorkerFrame(root, workerStartFrame.file(), frame)
	}
}

func (s *Server) readDetachedWorkerStart(root *os.Root, planned workerRunIdentity) (hub.LaunchProcess, bool) {
	var start detachedWorkerStart
	frame, err := readWorkerFrame(root, workerStartFrame.file())
	if err != nil {
		return start.Process, false
	}
	a, err := s.handoffCipher()
	if err != nil {
		return start.Process, false
	}
	raw, err := openWorkerFrame(a, workerStartFrame, planned, frame)
	if err != nil || json.Unmarshal(raw, &start) != nil || start.Process.PID <= 0 {
		return start.Process, false
	}
	return start.Process, true
}
