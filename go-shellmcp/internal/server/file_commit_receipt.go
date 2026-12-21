package server

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// Only the authenticated staged offer can supply the operation key. Rebuild
// the same input digest used by runCallbackTool, excluding the delivery ID.
func fileCommitDelivery(job string, args map[string]any, acl *hub.FilesystemACL, q hub.QueueJob) (hub.TaskResult, string, bool) {
	if !q.DurableOffer || q.ID != job || q.OperationID == "" || q.ToolName != "file_transfer" || originalOffer(q) {
		return hub.TaskResult{}, "", false
	}
	var policy any
	if acl != nil || q.FilesystemACL != nil {
		if !sameFilesystemACL(acl, q.FilesystemACL) {
			return hub.TaskResult{}, "", false
		}
		p := *acl
		p.JobID = ""
		policy = p
	}
	digest, err := operationDigest([]any{q.ToolName, args, policy})
	staged, stagedErr := operationDigest([]any{q.ToolName, q.Arguments, policy})
	return hub.TaskResult{ID: job, TraceID: normalizeTraceID(q.TraceID), TraceParent: q.TraceParent, OperationID: q.OperationID}, digest,
		err == nil && stagedErr == nil && digest == staged
}

func (s *Server) commitRecordedReplacement(ctx context.Context, args map[string]any, id string, t *binaryTransfer, root *os.Root, rel string) error {
	if _, err := t.dataFile.Seek(0, io.SeekStart); err != nil {
		return err
	}
	job, _ := ctx.Value(childTaskJobKey{}).(string)
	var out hub.TaskResult
	var digest string
	var staged bool
	if safeReceiptID(job) && s.cfg.OutboxDir != "" {
		q, err := s.readOffer(filepath.Join(s.cfg.OutboxDir, ".handoff", job+".json"), job)
		if err == nil {
			acl, _ := filesystemACLFromContext(ctx)
			out, digest, staged = fileCommitDelivery(job, args, acl, q)
		}
	}
	return publishTransfer(t, root, rel, t.dataFile, func(rename func() error) error {
		if err := rename(); err != nil {
			return err
		}
		if err := syncCommitParent(t.parent); err != nil {
			// Publication happened, but durability is unknown. Retire the
			// handle rather than allowing another rename or a success replay.
			t.close()
			delete(s.transfers.items, id)
			return err
		}
		t.completed = true
		if staged {
			out.Result = transferResult(s.transferReceipt(id, t), true)
			if err := s.checkpointFileCommit(out, digest); err != nil {
				// Normal callback delivery still has the actual result and retries persistence.
				log.Printf("file commit checkpoint unavailable job=%s: %v", job, err)
			}
		}
		return nil
	})
}

// Publish the protected result before releasing the CAS lock. The existing
// orphan reconciler can consume the outbox even if the slot write is interrupted.
func (s *Server) checkpointFileCommit(out hub.TaskResult, digest string) error {
	location, _, ok := operationAddress(out.OperationID)
	if !ok {
		return errInvalidDispatch
	}
	out = s.protectReceipt(out)
	until := time.Now().Add(s.cfg.ReplayWindow)
	return s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		for i, r := range b.Slots {
			if r.Key == out.OperationID && r.Job == out.ID && r.Digest == digest && r.Expires == 0 && r.Worker == nil {
				if err := s.storeProtectedOutbox(out); err != nil {
					return false, err
				}
				b.Slots[i] = completedOperation(r, out, nil, until)
				return true, nil
			}
		}
		return false, errInvalidDispatch
	})
}
