package server

import (
	"context"
	"crypto/ecdh"
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"path/filepath"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

// The detached body uses the ordinary audited ShellMCP executor, but never
// uses the default on-disk stream capture. First support jobs already asking
// for sealed/withheld output. Other jobs must stay on the existing path.
const workerInlineStreamBytes = 8192
const workerMaxTimeoutSeconds = 300

func (s *Server) validateDetachedWorkerPayload(req shell.Request) error {
	if os.Geteuid() == 0 || s.sshClient != nil || s.cfg.sshConfigured() || s.cfg.OutputFilter != nil ||
		req.OnStarted != nil || req.MaskChunk != nil || s.cfg.LogLimit <= 0 || s.cfg.LogLimit > workerInlineStreamBytes ||
		req.SealedStreamLimit > workerInlineStreamBytes || req.Timeout < 0 || req.Timeout > workerMaxTimeoutSeconds ||
		(!req.WithholdOutput && len(req.OutputKey) == 0) {
		return errors.New("request requires the existing executor path")
	}
	if len(req.OutputKey) != 0 {
		if _, err := ecdh.X25519().NewPublicKey(req.OutputKey); err != nil {
			return errors.New("invalid worker output key")
		}
	}
	owner, err := user.Current()
	if err != nil {
		return errors.New("cannot establish worker account")
	}
	target, explicit := shell.TargetRunUser(req)
	if explicit || (target != "" && target != owner.Username) {
		return errors.New("detached worker does not change run-as account")
	}
	if req.Argv != nil && (len(req.Argv) == 0 || !filepath.IsAbs(req.Argv[0])) {
		return errors.New("detached argv requires an absolute entrypoint")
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
		result = s.protectReceipt(s.runCallbackJob(withExecutionTask(ctx, id.Job, req.TraceID, origin), id.Job, req))
	}
	result.OperationID = id.Operation
	portable, err := sealPortableReceipt(a, hub.TaskResult{Result: result.Portable, Error: result.Error, Process: result.Process, RedactionVersion: result.RedactionVersion})
	if err != nil {
		return err
	}
	result.Portable = nil
	payload, err := json.Marshal(workerTerminalPayload{Receipt: result, Portable: portable})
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
	if p.Receipt.ID != id.Job || p.Receipt.OperationID != id.Operation || len(p.Portable) > replayBytes {
		return workerTerminalPayload{}, errors.New("detached worker receipt does not match job")
	}
	return p, nil
}
