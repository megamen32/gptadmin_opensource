package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

// Non-native pending input is encrypted locally and excluded from replication.
const quorumPendingShellNamespace = "queued-shell-input"

// A node-page scan visits historical result payloads while the Hub mutex is held.
// Seek the queued-status index first; the explicit kind set matches its partial
// predicate. Sorting is then bounded by pending work, not completed history.
const pendingShellRecoveryIndex = "INDEXED BY task_records_status"
const pendingShellRecoveryWhere = "kind IN ('shell','relay') AND kind='shell' AND json_extract(payload,'$.server')=? AND json_extract(payload,'$.status')='queued' AND COALESCE(json_extract(payload,'$.started_at'),0)=0 AND json_type(payload,'$.sealed_pending')='object' AND COALESCE(json_extract(payload,'$.owner_id'),'')<>? ORDER BY json_extract(payload,'$.created_at'),key LIMIT 100"

type quorumPendingShellInput struct {
	OriginalPush     bool                 `json:"original_push,omitempty"`
	OriginalCommand  []byte               `json:"original_command,omitempty"`
	Arguments        map[string]any       `json:"arguments,omitempty"`
	Cmd              string               `json:"cmd,omitempty"`
	DisplayCmd       string               `json:"display_cmd,omitempty"`
	DisplayArguments map[string]any       `json:"display_arguments,omitempty"`
	Cwd              string               `json:"cwd,omitempty"`
	Env              map[string]any       `json:"env,omitempty"`
	SecretValues     []string             `json:"secret_values,omitempty"`
	FilesystemACL    *filesystemACLPolicy `json:"filesystem_acl,omitempty"`
}

func (s *Server) sealPendingShellInput(job *shellJob) (json.RawMessage, error) {
	if s.cfg.ConfigDir == "" || job == nil || job.ClientOperation || job.Status != "queued" || job.StartedAt != 0 {
		return nil, nil
	}
	if !operationwire.OriginalCommandSizeAllowed(job.originalCommand) {
		return nil, errors.New("queued original command exceeds transport budget")
	}
	if job.originalCommandStored != ([32]byte{}) && sha256.Sum256(job.originalCommand) != job.originalCommandStored {
		return nil, errors.New("queued original command identity conflict")
	}
	if job.quorumPendingUnmaterialized {
		if len(job.quorumPendingSealed) == 0 {
			return nil, errors.New("queued quorum input is unavailable")
		}
		return append(json.RawMessage(nil), job.quorumPendingSealed...), nil
	}

	// DisplayCmd and DisplayArguments are read but not written: 1277 refuses
	// unknown fields, and one such command blocks the server's whole queue. After
	// a recovery the job shows the rewritten command, which names no value.
	// Write them once 1277 is no longer a version to return to.
	payload := quorumPendingShellInput{OriginalCommand: bytes.Clone(job.originalCommand), Arguments: job.Arguments, Cmd: job.Cmd, Cwd: job.Cwd, Env: job.Env, SecretValues: job.SecretValues, FilesystemACL: job.FilesystemACL}
	payload.OriginalPush = job.originalPush
	plain, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(plain)
	if len(job.quorumPendingSealed) > 0 && job.quorumPendingDigest == digest {
		return append(json.RawMessage(nil), job.quorumPendingSealed...), nil
	}
	sealed, err := s.sealPendingValue(quorumPendingShellNamespace, job.ID, plain)
	if err != nil {
		return nil, err
	}
	job.quorumPendingSealed = append(json.RawMessage(nil), sealed...)
	job.quorumPendingDigest = digest
	if len(job.originalCommand) != 0 {
		job.originalCommandStored = sha256.Sum256(job.originalCommand)
	}
	return sealed, nil
}

// recoverQuorumPendingShellLocked claims a bounded page after quorum leadership
// verification, or after proving that the local shared-disk owner has exited. A queued
// record was never dispatched: dispatch durably marks it running before any
// bytes are delivered. Started and uncertain records are never selected.
// Callers hold s.mu and must still persist the later dispatch before delivery.
func (s *Server) recoverQuorumPendingShellLocked(ctx context.Context, name string) error {
	if s.cfg.ConfigDir == "" {
		return nil
	}
	// A configured quorum path can remain in a shared env snapshot after a
	// failed staged start. Only an actually initialized quorum node must fence
	// local recovery; ordinary controller mode must recover its admitted queue
	// through the local owner path.
	if s.quorumNode != nil {
		if s.quorumNode.Status().VoterCount < quorumMinimumVoters {
			return errors.New("quorum voter set is not ready")
		}
		if err := s.quorumNode.VerifyLeader(ctx); err != nil {
			return err
		}
		if err := s.taskQuorumReplicaReady(); err != nil {
			return err
		}
		if !s.quorumControlOnly() {
			return nil // Never replay a previous writer's local or legacy replicated input.
		}
	}
	owner, err := s.ensureTaskOwnerLocked()
	if err != nil {
		return err
	}
	where := pendingShellRecoveryWhere
	state, err := s.readTaskRecordsSQLIndexed(where, false, pendingShellRecoveryIndex, []any{name, owner})
	if err != nil {
		return err
	}
	tasks := make([]persistedShellTask, 0, len(state.Shell))
	for _, p := range state.Shell {
		tasks = append(tasks, p)
	}
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].CreatedAt != tasks[j].CreatedAt {
			return tasks[i].CreatedAt < tasks[j].CreatedAt
		}
		return tasks[i].ID < tasks[j].ID
	})
	recovered := false
	for _, p := range tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.quorumNode != nil {
			if err := s.quorumNode.VerifyLeader(ctx); err != nil {
				return err
			}
		} else {
			alive, err := s.taskOwnerAlive(p.OwnerID)
			if err != nil {
				return err
			}
			if alive {
				continue
			}
		}
		if err := s.refreshTaskRecordsLocked(p.ID); err != nil {
			return err
		}
		job := s.shellJobs[p.ID]
		if job == nil || job.Revision != p.Revision || job.Status != "queued" || job.StartedAt != 0 || !job.quorumPendingUnmaterialized {
			continue
		}
		plain, err := s.openPendingValue(quorumPendingShellNamespace, p.ID, p.SealedPending)
		if err != nil {
			return fmt.Errorf("authenticate queued quorum task input: %w", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(plain))
		decoder.UseNumber()
		decoder.DisallowUnknownFields()
		var input quorumPendingShellInput
		if err := decoder.Decode(&input); err != nil {
			return errors.New("invalid queued quorum task input")
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			return errors.New("invalid trailing queued quorum task input")
		}
		if !operationwire.OriginalCommandSizeAllowed(input.OriginalCommand) {
			return errors.New("queued original command exceeds transport budget")
		}
		change := s.beginTaskMutationLocked(p.ID)
		job.OwnerID = owner
		job.sequenceAdmissionSelector = p.SequenceAdmissionSelector
		job.originalPush = input.OriginalPush
		job.originalCommand = bytes.Clone(input.OriginalCommand)
		if len(job.originalCommand) != 0 {
			job.originalCommandStored = sha256.Sum256(job.originalCommand)
		}
		job.Arguments = input.Arguments
		job.Cmd = input.Cmd
		job.DisplayCmd = input.DisplayCmd
		job.DisplayArguments = input.DisplayArguments
		job.Cwd = input.Cwd
		job.Env = input.Env
		job.SecretValues = input.SecretValues
		job.FilesystemACL = input.FilesystemACL
		job.quorumPendingSealed = append(json.RawMessage(nil), p.SealedPending...)
		job.quorumPendingDigest = sha256.Sum256(plain)
		job.quorumPendingUnmaterialized = false
		if err := change.commit(); err != nil {
			return err
		}
		found := false
		for _, id := range s.shellQueues[name] {
			if id == p.ID {
				found = true
				break
			}
		}
		if !found {
			s.shellQueues[name] = append(s.shellQueues[name], p.ID)
		}
		if job.originalPush {
			s.startOriginalSenderLocked(name)
		}
		recovered = true
	}
	if recovered {
		s.cond.Broadcast()
	}
	return nil
}
