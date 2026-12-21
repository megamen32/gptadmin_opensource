package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

var errV06OutcomeUnverified = errors.New("original operation outcome not durably verified")

// Only an independently authenticated native offer may enter from the queue.
// The draft local adapter remains isolated from connected executors.
func (s *Server) performLocalV06Claim(ctx context.Context, store *authority.V06RightsStore,
	expected originalenvelope.Expected, envelope originalenvelope.Envelope, job string,
	run func(originalenvelope.Verified, originalenvelope.Operation) hub.TaskResult, native ...nativeAdmission) (hub.TaskResult, error) {
	if s == nil || s.identity == nil || s.identity.ServerID == "" || len(native) > 1 ||
		len(native) == 0 && (s.hub != nil || s.cfg.HubURL != "" || ctx.Err() != nil) ||
		!s.cfg.OperationSequenceV1 || store == nil || run == nil || !safeReceiptID(job) {
		return hub.TaskResult{}, authority.ErrDenied
	}
	expected.Arguments = bytes.Clone(expected.Arguments)
	envelope.Operation.Record.Arguments = bytes.Clone(envelope.Operation.Record.Arguments)
	envelope.Operation.Signature = bytes.Clone(envelope.Operation.Signature)
	envelope.Rights.Record.Allow = slices.Clone(envelope.Rights.Record.Allow)
	envelope.Rights.Record.EffectClasses = slices.Clone(envelope.Rights.Record.EffectClasses)
	envelope.Rights.Signature = bytes.Clone(envelope.Rights.Signature)
	if envelope.Rights.Record.NotAfter != nil {
		at := *envelope.Rights.Record.NotAfter
		envelope.Rights.Record.NotAfter = &at
	}
	command := envelope.Operation.Record
	var input any = command.CommandHash
	if len(native) == 1 {
		n := native[0]
		if store != s.nativeRights || s.usesSSH() || n.version == 0 || n.job != job {
			return hub.TaskResult{}, authority.ErrDenied
		}
		command = n.command.Operation()
		input = nativeJournalInput{ReceiptID: job, OriginalSHA256: n.digest, replayScope: n.replayScope}
	}
	// Use the existing seq1 journal. The private stream namespace is bound to
	// the domain/executor/public subject and never the revision of its Rights.
	scope, err := json.Marshal([]any{"bza/local-v06/operation-stream-v1", command.Domain, command.Executor, command.Subject})
	if err != nil {
		return hub.TaskResult{}, authority.ErrDenied
	}
	stream, request := sha256.Sum256(scope), sha256.Sum256(command.ID[:])
	address := operationwire.Envelope{
		Stream: hex.EncodeToString(stream[:]), Sequence: command.ClientSequence, Request: hex.EncodeToString(request[:]),
	}.String()
	if _, ok := operationwire.Parse(address); !ok {
		return hub.TaskResult{}, authority.ErrDenied
	}
	var verified originalenvelope.Verified
	var claimErr error
	var ran bool
	var refusal hub.TaskResult
	gate := func(claim func() error) error {
		reserve := func(v originalenvelope.Verified) error {
			if err := ctx.Err(); err != nil && len(native) == 0 {
				return err
			}
			if len(native) == 1 && v.RightsVersion != native[0].version {
				return authority.ErrDenied
			}
			verified = v
			return claim()
		}
		if len(native) == 1 {
			claimErr = store.WithNativeClaim(s.identity.ServerID, time.Now, native[0].command, reserve)
		} else {
			claimErr = store.WithVerifiedV06Claim(s.identity.ServerID, time.Now, expected, envelope, reserve)
		}
		return claimErr
	}
	s.performObservedOperation(ctx, address, hub.TaskResult{ID: job}, input, func() hub.TaskResult {
		ran = true
		if err := ctx.Err(); err != nil {
			// Consume the accepted sequence even for a pre-start cancellation.
			// Otherwise the encrypted handoff could start it after a restart.
			if len(native) == 1 {
				return operationFailure(hub.TaskResult{ID: job}, "cancelled")
			}
			return operationFailure(hub.TaskResult{ID: job}, "task_outcome_unknown")
		}
		out := run(verified, command)
		out.ID = job
		return out
	}, func(out hub.TaskResult) {
		if !ran {
			refusal = out
		}
	}, nil, gate)
	if claimErr != nil {
		return hub.TaskResult{}, claimErr
	}
	if verified.RightsVersion == 0 {
		return hub.TaskResult{}, authority.ErrDenied
	}
	if refusal.Error != nil {
		if len(native) == 1 {
			s.deliverOperationReplay(refusal, "")
		}
		return hub.TaskResult{}, errV06OutcomeUnverified
	}
	// The ordinary observer is called before outbox/journal completion. Do
	// not turn a write failure after an effect into a receipt or a replay.
	digest, err := operationDigest(input)
	if err != nil {
		return hub.TaskResult{}, errV06OutcomeUnverified
	}
	location, sequence, valid := operationAddress(address)
	if !valid {
		return hub.TaskResult{}, errV06OutcomeUnverified
	}
	var out hub.TaskResult
	var receipt json.RawMessage
	var retry *operationRecord
	err = s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		if b.Retired[sequence.Stream].tooOld(sequence.Sequence) || b.Unknown.match(sha256.Sum256([]byte(address)), false) {
			return false, errV06OutcomeUnverified
		}
		for _, record := range b.Slots {
			if record.Key == address && record.Expires != 0 && len(record.Receipt) != 0 {
				if claim, signed := input.(nativeJournalInput); signed && record.Job != job && claim.matches(record) {
					retry = &record
					return false, nil
				}
				if record.Digest != digest {
					return false, errV06OutcomeUnverified
				}
				receipt = record.Receipt
				return false, json.Unmarshal(receipt, &out)
			}
		}
		return false, errV06OutcomeUnverified
	})
	if err == nil && retry != nil {
		n := native[0]
		aead, cipherErr := s.handoffCipher()
		plain, openErr := openPortableReceiptFor(aead, retry.Portable, n.replayScope)
		if cipherErr != nil || openErr != nil || n.replayScope == "" {
			s.deliverOperationReplay(operationFailure(hub.TaskResult{ID: job}, "operation_completed_result_unavailable"), "")
			return hub.TaskResult{}, errV06OutcomeUnverified
		}
		out, err = resealShellReceipt(n.outputKey, job, plain)
		if err != nil {
			return hub.TaskResult{}, err
		}
		receipt, err = json.Marshal(out)
		if err != nil {
			return hub.TaskResult{}, err
		}
		return out, s.deliverNativeReceipt(ctx, n, receipt)
	}
	if err != nil || out.ID == "" {
		return hub.TaskResult{}, errV06OutcomeUnverified
	}
	if len(native) == 1 {
		if out.ID != job || out.OperationID != address {
			return hub.TaskResult{}, errV06OutcomeUnverified
		}
		if err := s.deliverNativeReceipt(ctx, native[0], receipt); err != nil {
			return out, err
		}
	}
	if detail, ok := out.Error.(map[string]any); ok && detail["code"] == "task_outcome_unknown" {
		return out, errV06OutcomeUnverified
	}
	return out, nil
}
