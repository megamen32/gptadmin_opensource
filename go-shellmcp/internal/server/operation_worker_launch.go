//go:build linux || darwin

package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/output"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

const detachedWorkerFlag = "--internal-detached-operation-v1"
const detachedWorkerPrefix = "gptadmin-detached-"

// The launch must claim its operation before this deadline. Afterwards the
// executor fences it, so a worker that starts late cannot run the command.
const detachedLaunchDeadline = 5 * time.Second

// A build that cannot seal local output refuses this argument before it claims
// the command, which then takes the ordinary path.
const detachedLocalOutput = "local-output"

// SetDetachedWorkerExecutable enrolls the program of the separate command worker. The caller
// passes a program that handles DetachedWorkerCLI. Call it before serving.
func (s *Server) SetDetachedWorkerExecutable(executable string) {
	if !filepath.IsAbs(executable) || s.usesSSH() || detachedWorkerBackend() == "" {
		return
	}
	if _, err := currentWorkerBoot(); err != nil {
		return
	}
	s.detachedWorkerExecutable = executable
}

// detachedWorkerUnit returns the random token of a worker name for a backend.
func detachedWorkerUnit(unit string) bool {
	token := strings.TrimSuffix(strings.TrimPrefix(unit, detachedWorkerPrefix), ".service")
	raw, err := hex.DecodeString(token)
	return err == nil && len(raw) == 16 && unit == detachedWorkerPrefix+token+".service"
}

// DetachedWorkerCLI is a local entry point, not an MCP/API route. The process
// proves which launch it is and consumes only the pre-authorized operation's
// immutable encrypted intent.
func DetachedWorkerCLI(ctx context.Context, args []string) (bool, error) {
	if len(args) == 0 || args[0] != detachedWorkerFlag {
		return false, nil
	}
	if len(args) != 9 && (len(args) != 10 || args[9] != detachedLocalOutput) {
		return true, errors.New("invalid detached worker configuration")
	}
	unit := args[3]
	if !detachedWorkerUnit(unit) {
		return true, errors.New("invalid detached worker unit")
	}
	op, job, ok := strings.Cut(args[2], ":")
	if !ok {
		return true, errors.New("invalid detached worker operation")
	}
	invocation, err := detachedWorkerInvocation(ctx, unit)
	if err != nil {
		return true, err
	}
	boot, err := currentWorkerBoot()
	if err != nil {
		return true, err
	}
	limit, err := strconv.ParseInt(args[8], 10, 64)
	if err != nil || limit <= 0 || limit > output.MaximumInlineTailBytes {
		return true, errors.New("invalid detached worker output limit")
	}
	plan := workerRunIdentity{Operation: op, Job: job, Unit: unit, Boot: boot, Invocation: invocation}
	if !plan.complete() {
		return true, errors.New("invalid detached worker operation")
	}
	s := New(Config{IdentityDir: args[1], Name: args[4], AuditLog: args[5], OutboxDir: args[6], SpillDir: args[7], LogLimit: limit})
	s.commandWorker = true
	defer s.Close()
	root, err := s.openWorkerOperationStorage(plan.Operation, false)
	if err != nil {
		return true, err
	}
	defer root.Close()
	return true, s.executeStagedDetachedWorker(ctx, root, plan)
}

// runDetachedShellCallback hands an accepted command to a process that survives
// this daemon. handled=false means the command certainly has not started and
// the ordinary path may run it.
func (s *Server) runDetachedShellCallback(ctx context.Context, op, job string, req shell.Request, origin ...map[string]any) (hub.TaskResult, bool) {
	out := hub.TaskResult{ID: job, TraceID: req.TraceID, TraceParent: req.TraceParent}
	if s.detachedWorkerExecutable == "" || time.Now().Unix() < s.detachedWorkerPausedTo.Load() || op == "" || len(origin) > 1 ||
		!filepath.IsAbs(s.cfg.IdentityDir) || !filepath.IsAbs(s.cfg.OutboxDir) || !safeReceiptID(job) ||
		s.validateDetachedWorkerPayload(req) != nil || shell.CheckSelfServiceControl(req) != nil {
		return out, false
	}
	if s.masksLocally(req) {
		// Without its mask the output is not readable later. The ordinary path
		// refuses such a command before it starts.
		if _, _, err := s.cfg.OutputFilter(job); err != nil {
			return out, false
		}
	}
	// The encrypted durable offer is needed by the existing queue recovery
	// loop and the authenticated cancellation path after this daemon exits.
	offer, err := s.readOffer(filepath.Join(s.cfg.OutboxDir, ".handoff", job+".json"), job)
	if err != nil || offer.ID != job || offer.OperationID != op || !offer.DurableOffer ||
		(offer.ToolName != "" && offer.ToolName != "shell_exec") {
		return out, false
	}
	boot, err := currentWorkerBoot()
	if err != nil {
		return out, false
	}
	// A replaced or removed program cannot start a worker.
	if info, err := os.Stat(s.detachedWorkerExecutable); err != nil || !info.Mode().IsRegular() {
		return out, false
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return out, false
	}
	plan := workerRunIdentity{Operation: op, Job: job, Unit: detachedWorkerPrefix + hex.EncodeToString(token[:]) + ".service", Boot: boot}
	root, err := s.openWorkerOperationStorage(op, true)
	if err != nil {
		return out, false
	}
	defer root.Close()
	var auditOrigin map[string]any
	if len(origin) > 0 {
		auditOrigin = origin[0]
	}
	if err := s.stageDetachedWorkerIntent(root, plan, req, auditOrigin); err != nil {
		if os.IsExist(err) {
			// A directory of an earlier run of this very operation.
			return operationFailure(out, "task_outcome_unknown"), true
		}
		return out, false
	}
	deadline := time.Now().Add(detachedLaunchDeadline)
	if err := s.bindDetachedOperation(plan, deadline); err != nil {
		return operationFailure(out, "task_outcome_unknown"), true
	}
	launched := ctx.Err() == nil
	if launched {
		args := []string{detachedWorkerFlag, s.cfg.IdentityDir, op + ":" + job, plan.Unit,
			s.cfg.Name, s.cfg.AuditLog, s.cfg.OutboxDir, s.cfg.SpillDir, strconv.FormatInt(s.cfg.LogLimit, 10)}
		if s.masksLocally(req) {
			args = append(args, detachedLocalOutput)
		}
		launchCtx, cancel := context.WithDeadline(ctx, deadline)
		err = s.launchDetachedWorker(launchCtx, plan, req, args)
		cancel()
		launched = err == nil
	}
	if !launched {
		// First writer wins: after this fence no worker can claim the command.
		if a, e := s.handoffCipher(); e == nil {
			_ = fenceDetachedWorkerLaunch(root, a, plan)
		}
	}
	return s.awaitDetachedOperation(ctx, root, out, operationRecord{Key: op, Job: job, Worker: &workerReservation{PreparedUnit: plan, StartDeadline: deadline.UnixNano()}})
}

// awaitDetachedOperation follows the worker until it has a result, this daemon
// stops, or the launch is proven never to have begun.
func (s *Server) awaitDetachedOperation(ctx context.Context, root *os.Root, out hub.TaskResult, record operationRecord) (hub.TaskResult, bool) {
	pending := out
	pending.Error = detachedReceiptPending{}
	started, cancelled := false, ctx.Done()
	var cancelDeadline <-chan time.Time
	begin := time.Now()
	for {
		terminal, status, err := s.reconcileDetachedOperation(record, time.Now())
		if err != nil {
			return operationFailure(out, "task_outcome_unknown"), true
		}
		switch status {
		case workerReplayTerminal:
			terminal.Receipt.Portable = terminal.plain()
			return terminal.Receipt, true
		case workerNeverStarted:
			if ctx.Err() != nil {
				return operationFailure(out, "cancelled"), true
			}
			// Forget the reservation before the ordinary path runs the command:
			// afterwards a crash must again read as an unknown outcome.
			if err := s.unbindDetachedOperation(record.Worker.PreparedUnit); err != nil {
				return notStartedReceipt(out), true
			}
			s.pauseDetachedWorker(record.Job)
			return out, false
		case workerOutcomeUnknown:
			return operationFailure(out, "task_outcome_unknown"), true
		}
		if !started {
			started = s.reportDetachedStart(ctx, root, record)
		}
		wait := time.NewTimer(detachedPollInterval(time.Since(begin)))
		select {
		case <-s.callbackStopping:
			wait.Stop()
			return pending, true
		case <-cancelled:
			// The cancel is already staged for the worker. Give it a moment to
			// publish the cancelled receipt, then leave the rest to recovery.
			cancelled, cancelDeadline = nil, time.After(detachedCancelWait)
		case <-cancelDeadline:
			wait.Stop()
			return pending, true
		case <-wait.C:
		}
		wait.Stop()
	}
}

// detachedWorkerPause is how long commands take the ordinary path after a worker
// could not start, so a broken supervisor does not delay every command.
const detachedWorkerPause = 5 * time.Minute

func (s *Server) pauseDetachedWorker(job string) {
	s.detachedWorkerFallbacks.Add(1)
	s.detachedWorkerBudget.Store(nil)
	s.detachedWorkerPausedTo.Store(time.Now().Add(detachedWorkerPause).Unix())
	log.Printf("separate command worker did not start job=%s: commands do not survive a restart for %s", job, detachedWorkerPause)
}

const detachedCancelWait = 5 * time.Second

// detachedPollInterval keeps short commands quick without polling long ones hard.
func detachedPollInterval(elapsed time.Duration) time.Duration {
	switch {
	case elapsed < 2*time.Second:
		return 10 * time.Millisecond
	case elapsed < 30*time.Second:
		return 50 * time.Millisecond
	default:
		return 250 * time.Millisecond
	}
}

// reportDetachedStart forwards the real child PID, as the ordinary path does.
func (s *Server) reportDetachedStart(ctx context.Context, root *os.Root, record operationRecord) bool {
	process, ok := s.readDetachedWorkerStart(root, record.Worker.PreparedUnit)
	if !ok {
		return false
	}
	if s.hub != nil {
		postCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := s.hub.PostStarted(postCtx, s.cfg.Name, record.Job, process); err != nil {
			log.Printf("process start notification unavailable for job %s", record.Job)
		}
	}
	return true
}

func (s *Server) cancelDetachedWorkerByJob(job string) {
	if s.cfg.OutboxDir == "" || !safeReceiptID(job) {
		return
	}
	q, err := s.readOffer(filepath.Join(s.cfg.OutboxDir, ".handoff", job+".json"), job)
	if err != nil || q.OperationID == "" {
		return
	}
	root, err := s.openWorkerOperationStorage(q.OperationID, false)
	if err != nil {
		return
	}
	defer root.Close()
	// Resolve the authenticated planned unit through the original ledger.
	plan, err := s.findBoundDetachedOperation(q.OperationID, job)
	if err != nil {
		return
	}
	_ = s.stageDetachedWorkerCancel(root, plan)
}

func detachedWorkerSeconds(req shell.Request) int {
	if req.Timeout > 0 {
		return req.Timeout
	}
	return int(shell.DefaultTimeout / time.Second)
}

func workerRandomInvocation() (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", token), nil
}
