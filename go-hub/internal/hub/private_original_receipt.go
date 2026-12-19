//go:build gptadmin_v06_rehearsal

package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/gofrs/flock"
	rt "github.com/megamen32/gptadmin/go-shellmcp/runtime"
	"os"
	"path/filepath"
	"strings"
)

func privateOriginalCompletionKey(id string, digest [32]byte) string {
	return "v06-local-original:" + id + ":" + hex.EncodeToString(digest[:])
}
func (s *Server) commitPrivateOriginalReceipt(ctx context.Context, name, token, id string, digest [32]byte, result rt.V06RehearsalResult) error {
	if ctx.Err() != nil || !validPrivateOriginalScope(name, token, id, digest) {
		return errPrivateOriginalPoll
	}
	target := "shell:" + name
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.privateOriginalLocalOnlyLocked() || !s.privateOriginalCredentialLocked(target, sha256.Sum256([]byte(token))) || s.receiptCopyGeneration() != "" {
		return errPrivateOriginalPoll
	}
	pin := s.localShellIdentityLocked(target)
	evidence := result.BoundLocalTerminal(pin.ID, pin.Fingerprint, s.localExecutors[target]["public_key"], id, digest)
	if len(evidence) == 0 || len(evidence) > 4096 {
		return errPrivateOriginalPoll
	}
	var value string
	if json.Unmarshal(evidence, &value) != nil || value == "" {
		return errPrivateOriginalPoll
	}
	visible, ok := s.maskOutput(nil, value, true).(string)
	if !ok {
		return errPrivateOriginalPoll
	}
	row, err := s.readPrivateOriginalRow(ctx, id)
	if err != nil || row.LocalExecutor == nil || *row.LocalExecutor != *pin || row.ID != id || row.Server != name || row.ReceiptTarget != target || row.ToolName != "shell_exec" ||
		row.OwnerID == "" || row.RequestKey != privateOriginalCompletionKey(id, digest) || row.VaultUse != nil || row.ApprovalID != "" || row.ParentTaskID != "" || len(row.ReceiptRedactionSealed) != 0 {
		return errPrivateOriginalPoll
	}
	scope, scoped, handleErr := decodeOwnerHandle(id)
	if handleErr != nil || (scoped && (scope.Kind != "task" || scope.OwnerID != s.localReadbackOwnerIDLocked())) {
		return errPrivateOriginalPoll
	}
	if row.Status == "completed" && row.DoneAt != 0 && row.Error == nil && row.Result == visible {
		return nil
	}
	if row.Status != "queued" || row.StartedAt != 0 || row.DoneAt != 0 || row.Error != nil || row.Result != nil ||
		s.requestTTLExpiredLocked(row.CreatedAt) || len(row.SealedPending) == 0 || s.relayJobs[id] != nil {
		return errPrivateOriginalPoll
	}
	plain, err := s.openLocalPendingValue(quorumPendingShellNamespace, id, row.SealedPending)
	if err != nil {
		return errPrivateOriginalPoll
	}
	var input quorumPendingShellInput
	if json.Unmarshal(plain, &input) != nil || sha256.Sum256(input.OriginalCommand) != digest || ctx.Err() != nil || len(input.OriginalCommand) == 0 ||
		input.Cmd != "" || input.Cwd != "" || len(input.Arguments) != 0 || len(input.Env) != 0 || len(input.SecretValues) != 0 || input.FilesystemACL != nil {
		return errPrivateOriginalPoll
	}
	if row.OwnerID != s.taskOwner.id {
		if !scoped {
			return errPrivateOriginalPoll
		}
		return s.recoverPrivateOriginalTerminalLocked(ctx, row, visible)
	}
	job := s.shellJobs[id]
	if job == nil || job.RequestKey != row.RequestKey || job.OwnerID != row.OwnerID || job.Server != name || job.Status != "queued" || job.DoneAt != 0 ||
		job.StartedAt != 0 || job.LocalExecutor == nil || *job.LocalExecutor != *pin {
		return errPrivateOriginalPoll
	}
	change := s.beginTaskMutationLocked(id)
	job.Result = visible
	s.finishTaskRecordsLocked(id, "completed", nil)
	if err := change.commit(); err != nil {
		return err
	}
	s.cond.Broadcast()
	return nil
}

// This is a terminal write on the original local journal only. The retired
// owner remains in the row; being able to lock its existing lease after
// shutdown is not general task adoption or authority to redispatch.
func (s *Server) recoverPrivateOriginalTerminalLocked(ctx context.Context, row persistedShellTask, visible string) error {
	if row.OwnerID == "" || len(row.OwnerID) > 128 || strings.ContainsAny(row.OwnerID, "/\\.") || row.Revision <= 0 {
		return errPrivateOriginalPoll
	}
	path := filepath.Join(s.cfg.ConfigDir, "task-owners", row.OwnerID+".lock")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return errPrivateOriginalPoll
	}
	lease := flock.New(path)
	defer lease.Close()
	held, err := lease.TryLock()
	if err != nil || !held || ctx.Err() != nil {
		return errPrivateOriginalPoll
	}
	// Existing transaction.save uses the observed revision as a CAS, rejecting
	// a concurrent cancel, terminal write, or any change to the original row.
	// Keep the original owner binding and only settle its authentic result.
	row.Status = "completed"
	row.DoneAt = nowFloat()
	row.Result = visible
	row.SealedPending = nil
	if err := s.withTaskDatabase(func(tx *taskTransaction) error {
		if ctx.Err() != nil || tx.ownerControl != nil || tx.quorumEnabled {
			return errPrivateOriginalPoll
		}
		return tx.save(persistedTaskState{Shell: map[string]persistedShellTask{row.ID: row}})
	}); err != nil {
		return err
	}
	s.cond.Broadcast()
	return nil
}
