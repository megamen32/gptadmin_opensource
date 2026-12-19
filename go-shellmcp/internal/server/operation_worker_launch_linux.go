package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

// SetDetachedWorkerExecutable is called only by the standalone Linux program,
// before serving requests. Embedded nodes never opt in.
func (s *Server) SetDetachedWorkerExecutable(executable string) {
	if runtime.GOOS == "linux" && filepath.IsAbs(executable) && os.Geteuid() != 0 {
		s.detachedWorkerExecutable = executable
	}
}

func currentWorkerBoot() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	boot := strings.TrimSpace(string(b))
	if err != nil || len(boot) != 36 {
		return "", errors.New("worker boot identity unavailable")
	}
	return boot, nil
}

// DetachedWorkerCLI is a local service-manager entry point, not an MCP/API
// route. The processor verifies the worker's actual systemd invocation and
// consumes only the pre-authorized operation's immutable encrypted intent.
func DetachedWorkerCLI(ctx context.Context, args []string) (bool, error) {
	if len(args) == 0 || args[0] != "--internal-detached-operation-v1" {
		return false, nil
	}
	if len(args) != 9 || os.Geteuid() == 0 {
		return true, errors.New("invalid detached worker configuration")
	}
	unit := args[3]
	if !strings.HasPrefix(unit, "gptadmin-detached-") || !strings.HasSuffix(unit, ".service") || len(unit) != len("gptadmin-detached-")+32+len(".service") {
		return true, errors.New("invalid detached worker unit")
	}
	token, err := hex.DecodeString(strings.TrimSuffix(strings.TrimPrefix(unit, "gptadmin-detached-"), ".service"))
	if err != nil || len(token) != 16 {
		return true, errors.New("invalid detached worker unit")
	}
	envInvocation := os.Getenv("INVOCATION_ID")
	proofCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	output, err := exec.CommandContext(proofCtx, "systemctl", "--user", "show", "--property=MainPID", "--property=InvocationID", unit).Output()
	if err != nil || len(envInvocation) != 32 {
		return true, errors.New("detached worker supervisor proof unavailable")
	}
	name := fmt.Sprintf("MainPID=%d", os.Getpid())
	okPID, okInvocation := false, false
	for _, line := range strings.Split(string(output), "\n") {
		okPID = okPID || line == name
		okInvocation = okInvocation || line == "InvocationID="+envInvocation
	}
	if !okPID || !okInvocation {
		return true, errors.New("detached worker supervisor identity mismatch")
	}
	boot, err := currentWorkerBoot()
	if err != nil {
		return true, err
	}
	limit, err := strconv.ParseInt(args[8], 10, 64)
	if err != nil || limit <= 0 || limit > workerInlineStreamBytes {
		return true, errors.New("invalid detached worker output limit")
	}
	s := New(Config{IdentityDir: args[1], Name: args[4], AuditLog: args[5], OutboxDir: args[6], SpillDir: args[7], LogLimit: limit})
	defer s.Close()
	plan := workerRunIdentity{Operation: args[2], Unit: unit, Boot: boot, Invocation: envInvocation}
	// The service name and immutable encrypted intent also bind the original job.
	if op, job, ok := strings.Cut(args[2], ":"); ok {
		plan.Operation, plan.Job = op, job
	}
	if !plan.complete() {
		return true, errors.New("invalid detached worker operation")
	}
	root, err := s.openWorkerOperationStorage(plan.Operation, false)
	if err != nil {
		return true, err
	}
	defer root.Close()
	return true, s.executeStagedDetachedWorker(ctx, root, plan)
}

func (s *Server) runDetachedShellCallback(ctx context.Context, op, job string, req shell.Request, origin ...map[string]any) (hub.TaskResult, bool) {
	if s.detachedWorkerExecutable == "" || op == "" || !filepath.IsAbs(s.cfg.IdentityDir) || !filepath.IsAbs(s.cfg.OutboxDir) || len(origin) > 1 || s.validateDetachedWorkerPayload(req) != nil {
		return hub.TaskResult{}, false
	}
	// The encrypted durable offer is needed by the existing queue recovery
	// loop and the authenticated cancellation path after this daemon exits.
	if !safeReceiptID(job) {
		return hub.TaskResult{}, false
	}
	offer, offerErr := s.readOffer(filepath.Join(s.cfg.OutboxDir, ".handoff", job+".json"), job)
	if offerErr != nil || offer.ID != job || offer.OperationID != op || !offer.DurableOffer ||
		(offer.ToolName != "" && offer.ToolName != "shell_exec") {
		return hub.TaskResult{}, false
	}
	out := hub.TaskResult{ID: job, TraceID: req.TraceID, TraceParent: req.TraceParent}
	boot, err := currentWorkerBoot()
	if err != nil {
		return out, false
	}
	probeCtx, probeCancel := context.WithTimeout(ctx, 750*time.Millisecond)
	err = exec.CommandContext(probeCtx, "systemctl", "--user", "show", "--property=Version").Run()
	probeCancel()
	if err != nil {
		return out, false
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return operationFailure(out, "durable_worker_unavailable"), true
	}
	unit := fmt.Sprintf("gptadmin-detached-%x.service", token)
	plan := workerRunIdentity{Operation: op, Job: job, Unit: unit, Boot: boot}
	deadline := time.Now().Add(5 * time.Second)
	root, err := s.openWorkerOperationStorage(op, true)
	if err != nil {
		return operationFailure(out, "durable_worker_unavailable"), true
	}
	defer root.Close()
	var auditOrigin map[string]any
	if len(origin) > 0 {
		auditOrigin = origin[0]
	}
	if err := s.stageDetachedWorkerIntent(root, plan, req, auditOrigin); err != nil {
		return operationFailure(out, "task_outcome_unknown"), true
	}
	if err := s.bindDetachedOperation(plan, deadline); err != nil {
		return operationFailure(out, "task_outcome_unknown"), true
	}
	if ctx.Err() == nil {
		seconds := req.Timeout
		if seconds <= 0 {
			seconds = 30
		}
		limit := time.Duration(seconds+8) * time.Second
		launch, cancel := context.WithDeadline(ctx, deadline)
		_ = exec.CommandContext(launch, "systemd-run", "--user", "--no-block", "--collect", "--unit="+unit,
			"--property=KillMode=control-group", "--property=NoNewPrivileges=yes", "--property=RestrictSUIDSGID=yes",
			"--property=StandardOutput=null", "--property=StandardError=null",
			"--property=RuntimeMaxSec="+limit.String(), s.detachedWorkerExecutable, "--internal-detached-operation-v1",
			s.cfg.IdentityDir, op+":"+job, unit, s.cfg.Name, s.cfg.AuditLog, s.cfg.OutboxDir, s.cfg.SpillDir, strconv.FormatInt(s.cfg.LogLimit, 10)).Run()
		cancel()
	}
	record := operationRecord{Key: op, Job: job, Worker: &workerReservation{PreparedUnit: plan, StartDeadline: deadline.UnixNano()}}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		p, status, err := s.reconcileDetachedOperation(record, time.Now())
		if err != nil {
			return operationFailure(out, "task_outcome_unknown"), true
		}
		if status == workerReplayTerminal {
			if a, e := s.handoffCipher(); e == nil && len(p.Portable) > 0 {
				if replay, e := openPortableReceipt(a, p.Portable); e == nil {
					p.Receipt.Portable = replay.Result
				}
			}
			return p.Receipt, true
		}
		if status == workerOutcomeUnknown {
			return operationFailure(out, "task_outcome_unknown"), true
		}
		select {
		case <-ctx.Done():
			out.Error = detachedReceiptPending{}
			return out, true
		case <-tick.C:
		}
	}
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
