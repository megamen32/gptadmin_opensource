package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
	"log"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

type localShellAdmissionKey struct{}
type localShellAuthStateKey struct{}

type localShellExecutorIdentity struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
}

func (s *Server) localShellIdentityLocked(target string) *localShellExecutorIdentity {
	pin := s.localExecutors[target]
	if pin["server_id"] == "" || pin["fingerprint"] == "" || pin["public_key"] == "" || s.localExecutorTokens[target] == "" {
		return nil
	}
	return &localShellExecutorIdentity{ID: pin["server_id"], Fingerprint: pin["fingerprint"]}
}

func (s *Server) localShellEligibleLocked(target string) bool {
	agent := s.agents[target]
	if agent == nil || agent.Status == "disabled" || agent.Status == "awaiting_approval" || !truthyAny(agent.Meta["approved"]) {
		return false
	}
	owner, err := s.executorEnrollmentLocked(target)
	return err == nil && owner != nil && owner.bound() && owner.NodeID == s.quorumNode.Status().NodeID && owner.State != nodeStateDraining
}

// Move the majority/term fence to the admission of an exact addressable
// command. Its publishing transaction still binds any cross-Hub retry key.
// Only this live task owner holds the inputs and can hand them to its executor.
func (s *Server) fenceLocalShellHandoffLocked(r *http.Request, target string, job *shellJob) error {
	if s.quorumNode == nil && offlineShellMCP(r) {
		return s.fenceMemberOfflineShellLocked(r, target, job)
	}
	if !s.quorumControlOnly() || r == nil ||
		r.Context().Value(localShellAdmissionKey{}) != target || job.ToolName != "shell_exec" ||
		job.FilesystemACL != nil || job.ReceiptTarget != target || target != "shell:"+job.Server {
		return nil
	}
	if offlineShellMCP(r) {
		authority, ok := r.Context().Value(offlineShellAuthorityKey{}).(offlineShellAuthority)
		pin := s.localShellIdentityLocked(target)
		_, applyErr := s.quorumNode.ExternalApplyError()
		if !ok || applyErr != nil || authority.index == 0 || authority.index != s.quorumNode.ExternalAppliedIndex() || job.OwnerID == "" || !offlineShellProfileAllows(r, target) ||
			pin == nil || !s.offlineShellExecutorAllowedLocked(r, target) || r.Context().Err() != nil {
			return errExecutorUnavailable
		}
		job.LocalExecutor = pin
		job.offlineShell = true
		return nil
	}
	localAdmission := r.Context().Value(localShellAdmissionKey{}) == target
	if localAdmission {
		state, stateOK := r.Context().Value(localShellAuthStateKey{}).(authSnapshotState)
		pin := s.localShellIdentityLocked(target)
		if pin != nil {
			if !stateOK {
				if _, admitted := r.Context().Value(ownerAdmissionTermKey{}).(uint64); !admitted {
					return nil
				}
				return errExecutorUnavailable
			}
			if state.Pending || state.Generation == 0 || state != s.authState {
				return errExecutorUnavailable
			}
			if owner, err := s.executorEnrollmentLocked(target); err != nil {
				return errExecutorUnavailable
			} else if owner != nil && (!owner.bound() || owner.NodeID != s.quorumNode.Status().NodeID || owner.State == nodeStateDraining) {
				return errExecutorUnavailable
			}
			job.LocalExecutor = pin
			return nil
		}
	}
	if err := s.verifyOwnerDispatch(r.Context()); err != nil {
		return err
	}
	term, ok := r.Context().Value(ownerAdmissionTermKey{}).(uint64)
	if !ok || term == 0 || job.OwnerID == "" {
		return nil
	}
	pin := s.localShellIdentityLocked(target)
	if pin == nil {
		return nil // Remote executors still take the leader-owned poll path.
	}
	state, ok := r.Context().Value(localShellAuthStateKey{}).(authSnapshotState)
	if !ok || state.Pending || state.Generation == 0 || state != s.authState || !s.localShellEligibleLocked(target) {
		return errExecutorUnavailable
	}
	job.LocalExecutor = pin
	return nil
}

// A receipt can outlive the Hub process and its per-process token. Compare
// the re-registered identity to the enrollment fixed at original admission.
func (s *Server) localShellReceiptMatchesLocked(r *http.Request, job *shellJob) bool {
	if job.LocalExecutor == nil {
		return true
	}
	target := "shell:" + job.Server
	pin := s.localShellIdentityLocked(target)
	return pin != nil && *pin == *job.LocalExecutor && tokenMatches(r, s.localExecutorTokens[target])
}

func (s *Server) localShellDeliveryFencedLocked(job *shellJob) bool {
	return s.quorumControlOnly() && !s.taskRuntimeClosed && s.taskOwner != nil && job.OwnerID == s.taskOwner.id && job.LocalExecutor != nil
}

func (s *Server) pollFencedLocalShell(w http.ResponseWriter, r *http.Request) bool {
	if !s.quorumControlOnly() || r.Method != http.MethodGet || r.Header.Get("X-GPTAdmin-Quorum-Forwarded") != "" ||
		!strings.HasPrefix(r.URL.Path, "/queue/") {
		return false
	}
	name := strings.TrimPrefix(r.URL.Path, "/queue/")
	if name == "" || name != canonicalShellQueueName(name) || strings.ContainsAny(name, "/\\") {
		return false
	}
	target := "shell:" + name
	s.mu.Lock()
	defer s.mu.Unlock()
	pin := s.localExecutors[target]
	token := s.localExecutorTokens[target]
	q := r.URL.Query()
	if len(s.shellQueues[name]) == 0 || s.taskRuntimeClosed || s.taskOwner == nil || token == "" || !tokenMatches(r, token) ||
		q.Get("server_id") != pin["server_id"] || q.Get("fingerprint") != pin["fingerprint"] || q.Get("public_key") != pin["public_key"] {
		return false
	}
	if agent := s.agents[target]; agent == nil || agent.Status == "disabled" || agent.Status == "awaiting_approval" {
		return false
	}
	eligible := s.localShellEligibleLocked(target)
	identity := localShellExecutorIdentity{ID: pin["server_id"], Fingerprint: pin["fingerprint"]}
	queue := s.shellQueues[name]
	limit := shellQueueResponseLimit(r)
	oversized := false
	inspected := 0
	var blocked []string
	needsRedaction := false
	needsDurable := false
	for _, id := range queue {
		job := s.shellJobs[id]
		if job == nil || job.originalPush || job.Status != "queued" || !s.localShellDeliveryFencedLocked(job) || *job.LocalExecutor != identity || (!eligible && !job.offlineShell) {
			continue
		}
		if inspected == 16 {
			break
		}
		inspected++
		if r.Context().Err() != nil {
			return true
		}
		if err := s.refreshTaskRecordsLocked(id); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task state unavailable; retry"})
			return true
		}
		if job.originalPush || job.quorumPendingUnmaterialized || job.Status != "queued" || !s.localShellDeliveryFencedLocked(job) || *job.LocalExecutor != identity || (!eligible && !job.offlineShell) {
			continue
		}
		if job.RequestKey != "" && r.URL.Query().Get("durable_accept") != "1" {
			needsDurable = true
			blocked = append(blocked, id)
			continue
		}
		if expired, err := s.expireQueuedRequestLocked(id, job.CreatedAt); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task state unavailable; retry"})
			return true
		} else if expired {
			continue
		}
		encoded, err := s.encodeShellQueueJobLocked(job, r)
		if errors.Is(err, errDurableAcceptanceCapability) {
			needsDurable = true
			blocked = append(blocked, id)
			continue
		}
		if errors.Is(err, errReceiptRedactionCapability) || errors.Is(err, errShellQueueMachineChanged) {
			needsRedaction = needsRedaction || errors.Is(err, errReceiptRedactionCapability)
			blocked = append(blocked, id)
			continue
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "queue payload cannot be encoded; job remains queued"})
			return true
		}
		if len(encoded)+1 > limit {
			oversized = true
			continue
		}
		if job.RequestKey != "" && r.URL.Query().Get("durable_accept") == "1" {
			if !s.offerAuditReadyLocked(w, job) {
				return true
			}
			writeShellQueueEnvelope(w, encoded)
			return true
		}
		if s.commitShellQueueDispatchLocked(w, job) {
			s.shellQueues[name] = slices.DeleteFunc(s.shellQueues[name], func(queued string) bool { return queued == id })
			writeShellQueueEnvelope(w, encoded)
		}
		return true
	}
	if len(blocked) > 0 {
		// A bounded scan must still allow an ordinary task beyond this window
		// to run while the executor is waiting for its compatible update.
		s.shellQueues[name] = append(slices.DeleteFunc(s.shellQueues[name], func(id string) bool { return slices.Contains(blocked, id) }), blocked...)
		if needsDurable {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "executor requires recoverable acceptance support", "retryable": true, "executed": false})
			return true
		}
		body := map[string]any{"runtime_settings": s.idleExecutorSettingsLocked(r)}
		if needsRedaction {
			body["required_receipt_redaction"] = 1
		}
		writeJSON(w, http.StatusOK, body)
		return true
	}
	if oversized {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"detail": "queue payload exceeds agent response limit; job remains queued; update agent"})
	}
	return oversized
}

type clientOperationKey struct{}

func shellQueuePayload(job *shellJob, settings any) map[string]any {
	origin := executionOriginForCaller(job.Caller)
	origin.ClientMeta = job.ClientMeta
	return map[string]any{"id": job.ID, "trace_id": job.TraceID, "traceparent": job.TraceParent, "tool_name": job.ToolName, "arguments": job.Arguments, "cmd": job.Cmd, "cwd": job.Cwd, "timeout": job.Timeout, "env": job.Env, "runtime_settings": settings, "execution_origin": origin}
}

func (s *Server) encodeShellQueueJobLocked(job *shellJob, r *http.Request) ([]byte, error) {
	opaque := len(job.originalCommand) != 0
	if job.sequenceAdmissionSelector != "" && (!opaque || !strings.HasPrefix(job.RequestKey, operationwire.Prefix)) {
		return nil, errDurableAcceptanceCapability
	}
	if opaque && (r == nil || r.URL.Query().Get(operationwire.OriginalCommandCapability) != "1" ||
		r.URL.Query().Get("durable_accept") != "1" || job.RequestKey == "" ||
		job.ClientOperation || job.ToolName != "shell_exec" || strings.HasSuffix(job.ID, historySuffix(job.Server)) ||
		len(job.quorumPendingSealed) == 0 || !operationwire.OriginalCommandSizeAllowed(job.originalCommand) ||
		job.originalCommandStored != sha256.Sum256(job.originalCommand)) {
		return nil, errDurableAcceptanceCapability
	}
	if !fileTransferMachineMatches(job.ToolName, job.MachineID, s.taskMachineIdentityLocked("shell:"+job.Server)) {
		return nil, errShellQueueMachineChanged
	}

	policy := s.queueReceiptRedaction(job, r)
	if len(job.SecretValues) > 0 && s.receiptCopyGeneration() != "" && policy == nil {
		return nil, errReceiptRedactionCapability
	}
	payload := shellQueuePayload(job, s.shellRuntimeSettingsLocked())
	if s.protectShellOutput(job) {
		if r == nil || r.URL.Query().Get("protected_output") != "1" {
			return nil, errReceiptRedactionCapability
		}
		target := "shell:" + job.Server
		local := s.localShellIdentityLocked(target) != nil && tokenMatches(r, s.localExecutorTokens[target])
		withhold := !local || r.URL.Query().Get("local_filter") != "1"
		if withhold && r.URL.Query().Get("sealed_output") == "1" {
			if key, err := s.receiptOutputKey(job.ID); err == nil {
				payload["output_key"] = key.PublicKey().Bytes()
				if len(job.SecretValues) == 0 && policy == nil {
					payload["sealed_stream_limit"] = min(s.hubSettingIntLocked("content_source_max_bytes"), receiptredaction.MaxSealedStream)
				}
			}
		}
		payload["withhold_output"] = withhold
	}
	if policy != nil {
		payload["receipt_redaction"] = policy
	}
	if !opaque && r != nil && r.URL.Query().Get("task_history") == "1" && strings.HasSuffix(job.ID, historySuffix(job.Server)) && (len(job.SecretValues) == 0 || policy != nil) {
		job.ClientHistory = true
		payload["history_record"] = historyRecord(job)
	}
	if r != nil && r.URL.Query().Get("call_journal") == "1" {
		payload["call_journal"] = s.callJournalBlock(job)
	}
	if job.ClientKey != "" {
		payload["idempotency_key"] = job.ClientKey
	}
	if job.RequestKey != "" {
		operationID := sha256Hex([]byte(job.RequestKey))
		if strings.HasPrefix(job.RequestKey, operationwire.Prefix) {
			if r == nil || !s.cfg.OperationSequenceV1 || r.URL.Query().Get(operationwire.Capability) != "1" || r.URL.Query().Get("durable_accept") != "1" {
				return nil, errDurableAcceptanceCapability
			}
			target := "shell:" + job.Server
			machine := s.taskMachineIdentityLocked(target)
			s.membershipMu.Lock()
			verified := s.sequenceExecutorIdentityBothLocked(target, machine)
			signedOK := !opaque || s.signedOfferBothLocked(job, target, verified)
			s.membershipMu.Unlock()
			if _, valid := operationwire.Parse(job.RequestKey); !valid || verified == "" || job.MachineID != verified || !signedOK || !s.sequenceAdmissionBindings.matches(job.sequenceAdmissionSelector, target, verified, job.Caller) {
				return nil, errShellQueueMachineChanged
			}
			operationID = job.RequestKey
		}
		payload["operation_id"] = operationID
		if r != nil && r.URL.Query().Get("durable_accept") == "1" {
			payload["durable_offer"] = true
		}
	}
	if job.FilesystemACL != nil {
		payload["filesystem_acl"] = job.FilesystemACL
	}
	if !opaque {
		s.attachConnectionRights(payload, job, r)
	}
	if opaque {
		// An unaware/downgraded executor must not find executable legacy
		// arguments alongside an opaque value it cannot independently verify.
		for _, k := range []string{"arguments", "cmd", "cwd", "env", "timeout"} {
			delete(payload, k)
		}
		payload["tool_name"] = operationwire.OriginalCommandTool
		payload[operationwire.OriginalCommandField] = bytes.Clone(job.originalCommand)
	}
	return json.Marshal(payload)
}

func (s *Server) commitShellQueueDispatchLocked(w http.ResponseWriter, job *shellJob) bool {
	if err := s.leaseShellQueueJobLocked(job); err != nil {
		log.Printf("task dispatch commit failed: %v", err)
		if errors.Is(err, errVaultOutboxFull) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "secret audit backlog full; retry polling", "retryable": true, "executed": false})
		} else {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task dispatch persistence failed; retry polling"})
		}
		return false
	}
	return true
}

func (s *Server) leaseShellQueueJobLocked(job *shellJob) error {
	previousStatus, previousStarted := job.Status, job.StartedAt
	job.Status = "running"
	job.StartedAt = nowFloat()
	if err := s.saveTaskStateLocked(job.ID); err != nil {
		job.Status, job.StartedAt = previousStatus, previousStarted
		return err
	}
	return nil
}

func writeShellQueueEnvelope(w http.ResponseWriter, encoded []byte) {
	encoded = append(encoded, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

// Preserve the order of the established literal redaction rules. The grant
// carries only a protocol version; variable names are sent only in the primary
// queue to the executor that already needs the environment to run this job.
func (s *Server) queueReceiptRedaction(j *shellJob, r *http.Request) *receiptredaction.Policy {
	if r == nil || (s.receiptCopyGeneration() == "" && r.URL.Query().Get("task_history") != "1") || r.URL.Query().Get("receipt_redaction") != "1" || j.ToolName != "shell_exec" || len(j.SecretValues) == 0 {
		return nil
	}
	keys := make([]string, 0, len(j.Env))
	for k := range j.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	names := make([]string, 0, len(j.SecretValues))
	for _, v := range j.SecretValues {
		if v == "" {
			continue
		}
		chosen := ""
		for _, k := range keys {
			if value, ok := j.Env[k].(string); ok && value == v && validSecretEnvName.MatchString(k) {
				chosen = k
				break
			}
		}
		if chosen == "" {
			return nil
		}
		names = append(names, chosen)
	}
	if len(names) == 0 {
		return nil
	}
	return &receiptredaction.Policy{Version: receiptredaction.Version, EnvNames: names}
}
