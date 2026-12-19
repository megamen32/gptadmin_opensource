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

// performLocalV06Claim is a private isolated adapter, with no production
// dispatch caller. The supplied tool implementation must be the same local
// registered one used to derive expected; this is not a new tool entry point.
func (s *Server) performLocalV06Claim(ctx context.Context, store *authority.V06RightsStore,
	expected originalenvelope.Expected, envelope originalenvelope.Envelope, job string,
	run func(originalenvelope.Verified, originalenvelope.Operation) hub.TaskResult) (hub.TaskResult, error) {
	if s == nil || s.identity == nil || s.identity.ServerID == "" || s.hub != nil || s.cfg.HubURL != "" ||
		!s.cfg.OperationSequenceV1 || store == nil || run == nil || !safeReceiptID(job) || ctx.Err() != nil {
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
	gate := func(claim func() error) error {
		claimErr = store.WithVerifiedV06Claim(s.identity.ServerID, time.Now, expected, envelope, func(v originalenvelope.Verified) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			verified = v
			return claim()
		})
		return claimErr
	}
	input := command.CommandHash
	s.performObservedOperation(ctx, address, hub.TaskResult{ID: job}, input, func() hub.TaskResult {
		if err := ctx.Err(); err != nil {
			return operationFailure(hub.TaskResult{ID: job}, "task_outcome_unknown")
		}
		out := run(verified, command)
		out.ID = job
		return out
	}, nil, nil, gate)
	if claimErr != nil {
		return hub.TaskResult{}, claimErr
	}
	// The ordinary observer is called before outbox/journal completion. Do
	// not turn a write failure after an effect into a receipt or a replay.
	digest, err := operationDigest(input)
	if err != nil {
		return hub.TaskResult{}, errV06OutcomeUnverified
	}
	location, _, valid := operationAddress(address)
	if !valid {
		return hub.TaskResult{}, errV06OutcomeUnverified
	}
	var out hub.TaskResult
	err = s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		for _, record := range b.Slots {
			if record.Key == address && record.Digest == digest && record.Expires != 0 && len(record.Receipt) != 0 {
				return false, json.Unmarshal(record.Receipt, &out)
			}
		}
		return false, errV06OutcomeUnverified
	})
	if err != nil || out.ID == "" {
		return hub.TaskResult{}, errV06OutcomeUnverified
	}
	if detail, ok := out.Error.(map[string]any); ok && detail["code"] == "task_outcome_unknown" {
		return out, errV06OutcomeUnverified
	}
	return out, nil
}
