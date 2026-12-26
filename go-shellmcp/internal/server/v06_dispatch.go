package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

type nativeAdmission struct {
	command     originalenvelope.NativeCommand
	version     uint64
	job         string
	digest      [32]byte
	replayScope string
	outputKey   []byte
}

type nativeJournalInput struct {
	ReceiptID      string
	OriginalSHA256 [32]byte
	replayScope    string
}

// Keep the original journal digest and receipt ID. A later delivery may only
// recover a separately protected result for the same signed bytes and grant.
func (input nativeJournalInput) matches(record operationRecord) bool {
	input.ReceiptID = record.Job
	digest, err := operationDigest(input)
	return err == nil && digest == record.Digest
}

func originalOffer(q hub.QueueJob) bool {
	return q.OriginalCommand != nil || q.ToolName == operationwire.OriginalCommandTool
}

// OriginalCommandReady is the executor-side condition for advertising the
// durable original_command_v1 transport. It does not grant a subject Rights.
func (s *Server) OriginalCommandReady() bool {
	return s != nil && s.nativeRights != nil && s.identity != nil && s.identity.ServerID != "" &&
		len(s.identity.PrivateKey) != 0 && s.cfg.OperationSequenceV1 && s.cfg.OutboxDir != "" && !s.usesSSH()
}

func sameNativeDelivery(a, b hub.QueueJob) bool {
	left, err := json.Marshal(a.ReceiptRedaction)
	right, otherErr := json.Marshal(b.ReceiptRedaction)
	return err == nil && otherErr == nil && bytes.Equal(left, right) && a.WithholdOutput == b.WithholdOutput &&
		bytes.Equal(a.OutputKey, b.OutputKey) && a.SealedStreamLimit == b.SealedStreamLimit
}

func decodeNativeOffer(q hub.QueueJob) (originalenvelope.NativeCommand, error) {
	if q.ToolName != operationwire.OriginalCommandTool || !q.DurableOffer || !safeReceiptID(q.ID) ||
		q.Cmd != "" || q.Cwd != "" || q.Timeout != 0 || len(q.Env) != 0 || len(q.Arguments) != 0 ||
		q.LocalDrain || q.Record != nil || q.History != nil || q.FilesystemACL != nil || q.IdentityChallenge != "" {
		return originalenvelope.NativeCommand{}, errOriginalCommandNotAdmitted
	}
	transport, ok := operationwire.Parse(q.OperationID)
	if !ok {
		return originalenvelope.NativeCommand{}, errOriginalCommandNotAdmitted
	}
	command, err := originalenvelope.DecodeNative(q.OriginalCommand)
	if err != nil {
		return originalenvelope.NativeCommand{}, errOriginalCommandNotAdmitted
	}
	op := command.Operation()
	// The Hub hashes the canonical operationID text. Its OAuth stream is a
	// routing key only; the durable executor stream is derived from the signer.
	request := sha256.Sum256([]byte(hex.EncodeToString(op.ID[:])))
	if transport.Sequence != op.ClientSequence || transport.Request != hex.EncodeToString(request[:]) {
		return originalenvelope.NativeCommand{}, errOriginalCommandNotAdmitted
	}
	return command, nil
}

// Both poll and encrypted handoff recovery enter here. Never accept a lease
// before local verification and durable staging. Acceptance is not a claim.
func (s *Server) acceptNativeOffer(ctx context.Context, q hub.QueueJob, stagedVersion uint64) error {
	if !s.OriginalCommandReady() || s.hub == nil || ctx.Err() != nil || !operationwire.OriginalCommandSizeAllowed(q.OriginalCommand) {
		return errOriginalCommandNotAdmitted
	}
	q.OriginalCommand = bytes.Clone(q.OriginalCommand)
	command, err := decodeNativeOffer(q)
	if err != nil {
		return err
	}
	if err := s.nativeRights.ReceiveNativeRights(s.identity.ServerID, command); err != nil {
		return err
	}
	req := shellRequestFromQueueJob(q, s.cfg.SpillDir)
	req.Argv = command.Argv()
	s.applyDefaults(&req)
	if shell.ValidateCommandSpec(req) != nil || shell.ImplicitRootExecutionError(req) != nil {
		return errOriginalCommandNotAdmitted
	}
	n := nativeAdmission{command: command, job: q.ID, digest: sha256.Sum256(q.OriginalCommand)}
	err = s.nativeRights.WithNativeClaim(s.identity.ServerID, time.Now, command, func(v originalenvelope.Verified) error {
		if stagedVersion != 0 && stagedVersion != v.RightsVersion {
			return authority.ErrDenied
		}
		n.version = v.RightsVersion
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	if len(q.OutputKey) != 0 {
		scope, err := operationDigest([]any{"native-replay-v1", q.OperationID, n.digest, n.version, q.ReceiptRedaction, q.WithholdOutput, q.SealedStreamLimit})
		if err != nil {
			return err
		}
		n.replayScope, n.outputKey = scope, bytes.Clone(q.OutputKey)
	}
	if stagedVersion == 0 {
		if err := s.stageFencedOffer(q, n.version); err != nil {
			return err
		}
	}
	terminal, err := s.hub.AcceptQueueJob(ctx, s.cfg.Name, q.ID)
	if err != nil {
		return err
	}
	if terminal {
		s.finishQueueOffer(q.ID)
		return nil
	}
	_, err = s.startOperationDispatch(ctx, q.OperationID, q.ID, true, func(runCtx context.Context) {
		s.journalJob(q, command.Argv())
		_, claimErr := s.performLocalV06Claim(runCtx, s.nativeRights, originalenvelope.Expected{}, originalenvelope.Envelope{}, q.ID,
			func(_ originalenvelope.Verified, _ originalenvelope.Operation) hub.TaskResult {
				if err := s.claimOperationDispatch(runCtx, q.ID); err != nil {
					return dispatchClaimFailure(hub.TaskResult{ID: q.ID}, err)
				}
				if runCtx.Err() != nil {
					return operationFailure(hub.TaskResult{ID: q.ID}, "cancelled")
				}
				return s.runCallbackJob(withExecutionTask(runCtx, q.ID, req.TraceID, q.ExecutionOrigin), q.ID, req)
			}, n)
		if claimErr != nil {
			log.Print("native original claim or terminal receipt unavailable")
		}
	})
	return err
}

// A retained original may have been ACKed locally while the owner lost its
// terminal. Requeue only the original protected bytes for that same job.
func (s *Server) deliverNativeReceipt(ctx context.Context, n nativeAdmission, raw json.RawMessage) error {
	job := n.job
	dir := s.cfg.OutboxDir
	offer, err := s.readStagedOffer(filepath.Join(dir, ".handoff", job+".json"), job)
	if err != nil || offer.ID != job || offer.RightsVersion != n.version || sha256.Sum256(offer.OriginalCommand) != n.digest {
		return errV06OutcomeUnverified
	}
	path := filepath.Join(dir, job+".json")
	if _, err := os.Lstat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	entry := outboxReceipt{JobID: job, Payload: raw, CreatedAt: time.Now().Unix()}
	if err := entry.save(path); err != nil {
		return err
	}
	s.finishQueueOffer(job)
	s.sendOutbox(ctx, job)
	return nil
}
