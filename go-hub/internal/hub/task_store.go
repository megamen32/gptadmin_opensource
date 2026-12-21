package hub

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const taskStateFilename = "tasks_state.json"

type persistedTaskState struct {
	SavedAt     float64                              `json:"saved_at"`
	Relay       map[string]persistedRelayTask        `json:"relay_jobs,omitempty"`
	Shell       map[string]persistedShellTask        `json:"shell_jobs,omitempty"`
	Idempotency map[string]persistedIdempotencyEntry `json:"idempotency,omitempty"`
}

type persistedIdempotencyEntry struct {
	Fingerprint string         `json:"fingerprint"`
	CreatedAt   time.Time      `json:"created_at"`
	JobID       string         `json:"job_id"`
	Response    map[string]any `json:"response"`
	Status      int            `json:"status"`
}

type persistedRelayTask struct {
	SealedPending json.RawMessage `json:"sealed_pending,omitempty"`
	RequestKey    string          `json:"request_key,omitempty"`
	Revision      int64           `json:"-"`
	OwnerID       string          `json:"owner_id,omitempty"`
	Caller        *taskCaller     `json:"caller,omitempty"`
	MachineID     string          `json:"machine_id,omitempty"`
	ID            string          `json:"id"`
	AgentID       string          `json:"agent_id,omitempty"`
	TraceID       string          `json:"trace_id,omitempty"`
	TraceParent   string          `json:"traceparent,omitempty"`
	Method        string          `json:"method,omitempty"`
	CreatedAt     float64         `json:"created_at"`
	StartedAt     float64         `json:"started_at,omitempty"`
	DoneAt        float64         `json:"completed_at,omitempty"`
	Status        string          `json:"status"`
	Result        map[string]any  `json:"result,omitempty"`
	Error         any             `json:"error,omitempty"`
	Params        map[string]any  `json:"params,omitempty"`
	ParentTaskID  string          `json:"parent_task_id,omitempty"`
}

type persistedShellTask struct {
	SequenceAdmissionSelector string          `json:"sequence_admission_selector,omitempty"`
	NativeReceiptSealed       json.RawMessage `json:"sealed_native_receipt,omitempty"`

	VaultUse               *vaultUseRecord             `json:"vault_use,omitempty"`
	ReceiptRedactionSealed json.RawMessage             `json:"sealed_receipt_redaction,omitempty"`
	LocalExecutor          *localShellExecutorIdentity `json:"local_executor,omitempty"`
	ChildTaskPollOnly      bool                        `json:"child_task_poll_only,omitempty"`
	ReceiptTarget          string                      `json:"receipt_target,omitempty"`
	SealedPending          json.RawMessage             `json:"sealed_pending,omitempty"`
	Timeout                int                         `json:"timeout,omitempty"`
	RequestKey             string                      `json:"request_key,omitempty"`
	Revision               int64                       `json:"-"`
	OwnerID                string                      `json:"owner_id,omitempty"`
	Caller                 *taskCaller                 `json:"caller,omitempty"`
	MachineID              string                      `json:"machine_id,omitempty"`
	ID                     string                      `json:"id"`
	Server                 string                      `json:"server,omitempty"`
	TraceID                string                      `json:"trace_id,omitempty"`
	TraceParent            string                      `json:"traceparent,omitempty"`
	ToolName               string                      `json:"tool_name,omitempty"`
	CreatedAt              float64                     `json:"created_at"`
	StartedAt              float64                     `json:"started_at,omitempty"`
	DoneAt                 float64                     `json:"completed_at,omitempty"`
	Status                 string                      `json:"status"`
	Result                 any                         `json:"result,omitempty"`
	Error                  any                         `json:"error,omitempty"`
	ApprovalID             string                      `json:"approval_id,omitempty"`
	ParentTaskID           string                      `json:"parent_task_id,omitempty"`
}

func (s *Server) taskStatePath() string {
	if s.cfg.ConfigDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.ConfigDir, taskStateFilename)
}

// saveTaskStateLocked commits only the selected tasks and their idempotency
// records. No IDs means an explicit full reconciliation (tests/imports only).
// A group includes its children so parent links/cancellation commit atomically.
func (s *Server) saveTaskStateLocked(taskIDs ...string) error {
	if err := s.requireSequenceQueue(); err != nil {
		return err
	}
	if s.taskRuntimeClosed {
		return errors.New("task runtime is closed")
	}
	path := s.taskStatePath()
	if path == "" {
		return nil
	}
	state := persistedTaskState{
		SavedAt:     nowFloat(),
		Relay:       make(map[string]persistedRelayTask),
		Shell:       make(map[string]persistedShellTask),
		Idempotency: make(map[string]persistedIdempotencyEntry),
	}
	cutoff := state.SavedAt - float64(s.hubSettingIntLocked("completed_job_retention_hours")*3600)
	selected := map[string]bool{}
	pending := append([]string(nil), taskIDs...)
	for len(pending) > 0 {
		id := pending[0]
		pending = pending[1:]
		if selected[id] {
			continue
		}
		selected[id] = true
		if group := s.relayJobs[id]; group != nil && group.Method == "task/group" {
			pending = append(pending, taskGroupChildIDs(group)...)
		}
	}
	relay := s.relayJobs
	shell := s.shellJobs
	if len(taskIDs) > 0 {
		relay = make(map[string]*relayJob, len(selected))
		shell = make(map[string]*shellJob, len(selected))
		for id := range selected {
			relay[id] = s.relayJobs[id]
			shell[id] = s.shellJobs[id]
		}
	}
	mask, maskErr := s.outputMask(nil, true)
	if maskErr != nil {
		return maskErr
	}
	for id, j := range relay {
		if j == nil || j.Method == "tools/call" {
			continue
		}
		if j.DoneAt > 0 && j.DoneAt < cutoff {
			continue
		}
		sealed, err := s.sealPendingRelayInput(j)
		if err != nil {
			return fmt.Errorf("seal queued relay input: %w", err)
		}
		safe := *j
		if j.Result != nil {
			v, e := mask.value(j.Result)
			if e != nil {
				return e
			}
			safe.Result = mapValue(v)
		}
		safe.Error, err = mask.value(j.Error)
		if err != nil {
			return err
		}
		j = &safe
		relayResult, err := boundPersistedMapResultWithLimit(j.Result, s.hubSettingIntLocked("receipt_result_max_bytes"))
		if err != nil {
			return fmt.Errorf("bound relay result: %w", err)
		}
		var params map[string]any
		if j.Method == "task/group" || j.Method == childSchemaMethod {
			params = persistableTaskParams(j.Params)
		} else if name, ok := j.Params["name"].(string); ok {
			// Retain catalog identity for task history, never executable arguments.
			params = map[string]any{"name": name}
		}
		state.Relay[id] = persistedRelayTask{SealedPending: sealed, ID: j.ID, RequestKey: j.RequestKey, Revision: j.Revision, OwnerID: j.OwnerID, Caller: j.Caller, MachineID: j.MachineID, AgentID: j.AgentID, TraceID: j.TraceID, TraceParent: j.TraceParent, Method: j.Method, Params: params, CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, DoneAt: j.DoneAt, Status: j.Status, Result: relayResult, Error: j.Error, ParentTaskID: j.ParentTaskID}
	}
	for id, j := range shell {
		if j == nil {
			continue
		}
		if strings.HasSuffix(id, historySuffix(j.Server)) {
			continue
		}
		if j.DoneAt > 0 && j.DoneAt < cutoff {
			continue
		}
		sealedPending, err := s.sealPendingShellInput(j)
		if err != nil {
			return fmt.Errorf("seal queued quorum task input: %w", err)
		}
		sealedReceipt, err := s.sealOriginalReceiptSecrets(j)
		if err != nil {
			return fmt.Errorf("seal original receipt redaction: %w", err)
		}
		safe := *j
		if j.ClientOperation {
			// Retain the caller's receipt, never the executor's retry key.
			safe.RequestKey = ""
		}
		safe.Result, err = mask.value(j.Result)
		if err != nil {
			return err
		}
		safe.Error, err = mask.value(j.Error)
		if err != nil {
			return err
		}
		j = &safe
		shellResult, err := s.persistedExecutorReceiptLocked(j)
		if err != nil {
			return fmt.Errorf("bound shell result: %w", err)
		}
		row := persistedShellTask{SequenceAdmissionSelector: j.sequenceAdmissionSelector, VaultUse: j.VaultUse, ReceiptRedactionSealed: sealedReceipt, LocalExecutor: j.LocalExecutor, ReceiptTarget: j.ReceiptTarget, ChildTaskPollOnly: j.ChildTaskPollOnly, SealedPending: sealedPending, Timeout: j.Timeout, ID: j.ID, RequestKey: j.RequestKey, Revision: j.Revision, OwnerID: j.OwnerID, Caller: j.Caller, MachineID: j.MachineID, Server: j.Server, TraceID: j.TraceID, TraceParent: j.TraceParent, ToolName: j.ToolName, CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, DoneAt: j.DoneAt, Status: j.Status, Result: shellResult, Error: redactSecretValues(j.Error, j.SecretValues), ApprovalID: j.ApprovalID, ParentTaskID: j.ParentTaskID}
		row.NativeReceiptSealed, err = s.sealNativeReceipt(row, j)
		if err != nil {
			return err
		}
		state.Shell[id] = row
	}
	nowTime := time.Now()
	for key, entry := range s.idempotency {
		if entry != nil && (shell[entry.JobID] != nil && strings.HasSuffix(entry.JobID, historySuffix(shell[entry.JobID].Server)) || relay[entry.JobID] != nil && relay[entry.JobID].Method == "tools/call") {
			continue
		}
		if entry == nil || entry.JobID == "" || entry.Response == nil || entry.Status == 0 || nowTime.Sub(entry.CreatedAt) > idempotencyTTL || (len(taskIDs) > 0 && !selected[entry.JobID]) {
			continue
		}
		select {
		case <-entry.Done:
			response, e := mask.value(entry.Response)
			if e != nil {
				return e
			}
			state.Idempotency[key] = persistedIdempotencyEntry{Fingerprint: entry.Fingerprint, CreatedAt: entry.CreatedAt, JobID: entry.JobID, Response: cloneMap(mapValue(response)), Status: entry.Status}
		default:
		}
	}

	var revisions map[string]int64
	err := s.withTaskDatabase(func(tx *taskTransaction) error {
		tx.vaultOutboxMax = s.hubSettingIntLocked("vault_outbox_max_events")
		for id, j := range shell {
			if j != nil && strings.HasSuffix(id, historySuffix(j.Server)) && j.VaultUse != nil {
				if err := tx.enqueueVaultUse(persistedShellTask{ID: id, VaultUse: j.VaultUse, StartedAt: j.StartedAt, Status: j.Status, Result: j.Result}); err != nil {
					return err
				}
			}
		}
		if err := tx.save(state); err != nil {
			return err
		}
		revisions = tx.revisions
		return tx.prune(cutoff, nowFloat()-idempotencyTTL.Seconds())
	})
	if err != nil {
		return err
	}
	for key, revision := range revisions {
		if strings.HasPrefix(key, "shell:") {
			id := strings.TrimPrefix(key, "shell:")
			if j := s.shellJobs[id]; j != nil {
				j.Revision = revision
				j.nativeReceiptSealed = state.Shell[id].NativeReceiptSealed
				if j.sequenceAdmissionSelector != "" && (j.StartedAt > 0 || taskTerminal(j.Status)) {
					discardNativeInput(j)
				}
			}
		}
		if strings.HasPrefix(key, "relay:") {
			if j := s.relayJobs[strings.TrimPrefix(key, "relay:")]; j != nil {
				j.Revision = revision
			}
		}
	}
	return nil
}

// deleteTaskRecordLocked durably consumes one completed receipt before the
// HTTP acknowledgement is returned. Revision binding prevents a stale Hub
// from deleting a newer task record, and the quorum tombstone keeps replicas
// from resurrecting the acknowledged row.
func (s *Server) deleteTaskRecordLocked(kind, id string, revision int64) error {
	if (kind != "shell" && kind != "relay") || id == "" {
		return errors.New("invalid task receipt deletion key")
	}
	if s.taskDatabasePath() == "" {
		return nil
	}
	return s.withTaskDatabase(func(tx *taskTransaction) error {
		var currentRevision int64
		err := tx.tx.QueryRow(`SELECT revision FROM task_records WHERE kind=? AND key=?`, kind, id).Scan(&currentRevision)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: missing %s/%s receipt", errTaskConflict, kind, id)
		}
		if err != nil {
			return err
		}
		if currentRevision != revision {
			return fmt.Errorf("%w: changed %s/%s receipt", errTaskConflict, kind, id)
		}
		if err := tx.captureQuorumRow("task_records/"+kind, id, nil, true); err != nil {
			return err
		}
		result, err := tx.tx.Exec(`DELETE FROM task_records WHERE kind=? AND key=? AND revision=?`, kind, id, revision)
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows != 1 {
			return fmt.Errorf("%w: changed %s/%s receipt", errTaskConflict, kind, id)
		}
		return nil
	})
}

func persistableTaskParams(params map[string]any) map[string]any {
	if len(params) == 0 {
		return nil
	}
	if compact, ok := compactPersistedOutput(params).(map[string]any); ok {
		return compact
	}
	return nil
}

func persistableShellResult(j *shellJob) any {
	return compactPersistedOutput(redactSecretValues(j.Result, j.SecretValues))
}

// persistedResultLimit bounds the payload written to the task store. Live
// responses and in-memory receipts keep the full result; only the durable
// copy of pathological multi-megabyte outputs is replaced by a marker so one
// agent transcript cannot dominate SQLite write amplification. Marshal errors
// still propagate so unserializable state keeps failing the transaction.
const persistedResultLimit = 1 << 20
const persistedStringLimit = 64 << 10
const persistedSpillPreviewLimit = 8 << 10

func boundPersistedResult(value any) (any, error) {
	return boundPersistedResultWithLimit(value, persistedResultLimit)
}
func boundPersistedResultWithLimit(value any, limit int) (any, error) {
	if value == nil {
		return nil, nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(data) <= limit {
		return value, nil
	}
	return map[string]any{"persisted_result_truncated": true,
		"reason": fmt.Sprintf("result exceeds the %d-byte durable copy limit", limit)}, nil
}

func boundPersistedMapResult(value map[string]any) (map[string]any, error) {
	return boundPersistedMapResultWithLimit(value, persistedResultLimit)
}
func boundPersistedMapResultWithLimit(value map[string]any, limit int) (map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(data) <= limit {
		return value, nil
	}
	return map[string]any{"persisted_result_truncated": true,
		"reason": fmt.Sprintf("result exceeds the %d-byte durable copy limit", limit)}, nil
}

func compactPersistedOutput(value any) any {
	return compactPersistedOutputWithLimits(value, persistedStringLimit, persistedSpillPreviewLimit)
}
func compactPersistedOutputWithLimits(value any, stringLimit, spillLimit int) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		spilled := truthy(v["_spilled"])
		for key, item := range v {
			if spilled && (key == "stdout" || key == "stderr") {
				if text, ok := item.(string); ok && len(text) > spillLimit {
					out[key] = receiptTail(text, spillLimit)
					continue
				}
			}
			out[key] = compactPersistedOutputWithLimits(item, stringLimit, spillLimit)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = compactPersistedOutputWithLimits(item, stringLimit, spillLimit)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(v))
		for i, item := range v {
			if compact, ok := compactPersistedOutputWithLimits(item, stringLimit, spillLimit).(map[string]any); ok {
				out[i] = compact
			}
		}
		return out
	case string:
		if len(v) > stringLimit {
			return "<persisted-output-truncated>\n" + receiptTail(v, stringLimit)
		}
		return v
	default:
		return value
	}
}
func receiptTail(text string, limit int) string {
	start := len(text) - limit
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return text[start:]
}

func (s *Server) loadTaskState() error {
	if err := s.requireSequenceQueue(); err != nil {
		return err
	}
	// A restart restores live work and at most one minute of terminal cache.
	// Historical payloads remain in SQLite and are hydrated by exact ID.
	state, err := s.readTaskRecordsQuery(fmt.Sprintf("kind = 'idempotency' OR done = 0 OR done >= %f", nowFloat()-taskCacheSeconds), false)
	if err != nil {
		return err
	}

	aliveOwners := map[string]bool{}
	for _, p := range state.Shell {
		if p.SequenceAdmissionSelector != "" && s.sequenceAdmissionBindings == nil {
			return errSequenceProvision
		}
		if p.OwnerID != "" {
			aliveOwners[p.OwnerID] = false
		}
	}
	for _, p := range state.Relay {
		if p.OwnerID != "" {
			aliveOwners[p.OwnerID] = false
		}
	}
	for owner := range aliveOwners {
		alive, err := s.taskOwnerAlive(owner)
		if err != nil {
			return err
		}
		aliveOwners[owner] = alive
	}
	now := nowFloat()
	var recoveredIDs []string
	for id, p := range state.Relay {
		alive := aliveOwners[p.OwnerID]
		status := p.Status
		errVal := p.Error
		done := p.DoneAt
		pending := status == "queued" && p.StartedAt == 0 && p.DoneAt == 0 && p.Method != "task/group" && p.Method != childSchemaMethod && len(p.SealedPending) > 0
		if status == "queued" && !alive && !pending {
			status = "failed"
			errVal = map[string]any{"code": "hub_restarted_before_dispatch", "message": "Hub restarted before queued relay task was dispatched; task was not replayed"}
			done = now
			recoveredIDs = append(recoveredIDs, id)
		}
		s.relayJobs[id] = &relayJob{pendingSealed: append(json.RawMessage(nil), p.SealedPending...), pendingUnmaterialized: pending, ID: p.ID, RequestKey: p.RequestKey, Revision: p.Revision, OwnerID: p.OwnerID, Caller: p.Caller, MachineID: p.MachineID, AgentID: p.AgentID, TraceID: p.TraceID, TraceParent: p.TraceParent, Method: p.Method, Params: p.Params, CreatedAt: p.CreatedAt, StartedAt: p.StartedAt, DoneAt: done, Status: status, Result: p.Result, Error: errVal, ParentTaskID: p.ParentTaskID}
	}
	for id, p := range state.Shell {
		alive := aliveOwners[p.OwnerID]
		status := p.Status
		errVal := p.Error
		done := p.DoneAt
		quorumPending := status == "queued" && p.StartedAt == 0 && len(p.SealedPending) > 0
		if status == "queued" && !alive && !quorumPending {
			status = "failed"
			errVal = map[string]any{"code": "hub_restarted_before_dispatch", "message": "Hub restarted before queued shell task was dispatched; task was not replayed"}
			done = now
			recoveredIDs = append(recoveredIDs, id)
		} else if status == "input_required" && !alive {
			status = "failed"
			errVal = map[string]any{"code": "hub_restarted_during_input_required", "message": "Hub restarted while task awaited approval; original arguments were intentionally not persisted and task was not replayed"}
			done = now
			recoveredIDs = append(recoveredIDs, id)
		}
		s.shellJobs[id] = &shellJob{sequenceAdmissionSelector: p.SequenceAdmissionSelector, VaultUse: p.VaultUse, receiptRedactionSealed: p.ReceiptRedactionSealed, LocalExecutor: p.LocalExecutor, ReceiptTarget: p.ReceiptTarget, ChildTaskPollOnly: p.ChildTaskPollOnly, quorumPendingSealed: append(json.RawMessage(nil), p.SealedPending...), quorumPendingUnmaterialized: quorumPending, Timeout: p.Timeout, ID: p.ID, RequestKey: p.RequestKey, Revision: p.Revision, OwnerID: p.OwnerID, Caller: p.Caller, MachineID: p.MachineID, Server: p.Server, TraceID: p.TraceID, TraceParent: p.TraceParent, ToolName: p.ToolName, CreatedAt: p.CreatedAt, StartedAt: p.StartedAt, DoneAt: done, Status: status, Result: p.Result, Error: errVal, ApprovalID: p.ApprovalID, ParentTaskID: p.ParentTaskID}
		s.shellJobs[id].nativeReceiptSealed = p.NativeReceiptSealed
		if status == "cancelled" && p.StartedAt > 0 && p.Server != "" {
			s.shellControls[p.Server] = append(s.shellControls[p.Server], shellControl{TaskID: p.ID})
		}
	}
	for key, p := range state.Idempotency {
		if p.JobID == "" || p.Response == nil || time.Since(p.CreatedAt) > idempotencyTTL {
			continue
		}
		done := make(chan struct{})
		close(done)
		s.idempotency[key] = &idempotencyEntry{Fingerprint: p.Fingerprint, CreatedAt: p.CreatedAt, Done: done, JobID: p.JobID, Response: cloneMap(p.Response), Status: p.Status}
	}
	if len(recoveredIDs) > 0 {
		return s.saveTaskStateLocked(recoveredIDs...)
	}
	return nil
}
