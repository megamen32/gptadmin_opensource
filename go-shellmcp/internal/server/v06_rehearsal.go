//go:build gptadmin_v06_rehearsal

package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

type V06RehearsalTool struct {
	Tool, Action string
	Arguments    []byte
	Run          func([]byte) (any, error)
}
type V06RehearsalResult struct {
	ReceiptID string
	Result    any
	proof     *v06RehearsalTerminal
}
type v06RehearsalTerminal struct {
	fingerprint, publicKey string
	executor, id           string
	original               [32]byte
	result                 []byte
}

func (r V06RehearsalResult) BoundLocalTerminal(executor, fingerprint, publicKey, id string, original [32]byte) []byte {
	if r.proof == nil || r.ReceiptID != id || r.proof.executor != executor || r.proof.fingerprint != fingerprint || r.proof.publicKey != publicKey || r.proof.id != id || r.proof.original != original {
		return nil
	}
	shown, err := json.Marshal(r.Result)
	if err != nil || !bytes.Equal(shown, r.proof.result) {
		return nil
	}
	return bytes.Clone(r.proof.result)
}

type V06RehearsalConsumer struct {
	executor *Server
	store    *authority.V06RightsStore
	tool     V06RehearsalTool
}

func (s *Server) NewV06RehearsalConsumer(anchor originalenvelope.Anchor, tool V06RehearsalTool) (*V06RehearsalConsumer, error) {
	if s == nil || s.identity == nil || s.identity.ServerID != anchor.Executor || s.hub != nil || s.cfg.HubURL != "" || !s.cfg.OperationSequenceV1 ||
		tool.Tool == "" || tool.Action == "" || len(tool.Arguments) == 0 || !operationwire.OriginalCommandSizeAllowed(tool.Arguments) || tool.Run == nil {
		return nil, authority.ErrDenied
	}
	store, err := authority.OpenV06Rights(s.cfg.IdentityDir, anchor, true)
	if err != nil {
		return nil, err
	}
	tool.Arguments = bytes.Clone(tool.Arguments)
	return &V06RehearsalConsumer{executor: s, store: store, tool: tool}, nil
}

func (c *V06RehearsalConsumer) InstallLocalRights(rights originalenvelope.SignedRights) error {
	return c.store.Apply(c.executor.identity.ServerID, rights)
}

func (c *V06RehearsalConsumer) Consume(ctx context.Context, id string, sealedOriginal []byte) (V06RehearsalResult, error) {
	if c == nil || ctx.Err() != nil || len(sealedOriginal) == 0 || !operationwire.OriginalCommandSizeAllowed(sealedOriginal) {
		return V06RehearsalResult{}, authority.ErrDenied
	}
	env, err := originalenvelope.DecodeRehearsalEnvelope(sealedOriginal)
	if err != nil {
		return V06RehearsalResult{}, authority.ErrDenied
	}
	op := env.Operation.Record
	expected := originalenvelope.Expected{Subject: op.Subject, ID: op.ID, ClientSequence: op.ClientSequence,
		Tool: c.tool.Tool, Action: c.tool.Action, EffectClass: "idempotent", Arguments: c.tool.Arguments}
	out, err := c.executor.performLocalV06Claim(ctx, c.store, expected, env, id,
		func(_ originalenvelope.Verified, original originalenvelope.Operation) hub.TaskResult {
			value, err := c.tool.Run(bytes.Clone(original.Arguments))
			if err != nil {
				return operationFailure(hub.TaskResult{ID: id}, "task_outcome_unknown")
			}
			return hub.TaskResult{ID: id, Result: value}
		})
	if err != nil {
		return V06RehearsalResult{}, err
	}
	if out.ID != id || out.Error != nil {
		return V06RehearsalResult{}, errV06OutcomeUnverified
	}
	stable, err := json.Marshal(out.Result)
	if err != nil {
		return V06RehearsalResult{}, errV06OutcomeUnverified
	}
	proof := &v06RehearsalTerminal{executor: c.executor.identity.ServerID, fingerprint: c.executor.identity.Fingerprint, publicKey: c.executor.identity.PublicKey, id: id, original: sha256.Sum256(sealedOriginal), result: stable}
	return V06RehearsalResult{ReceiptID: out.ID, Result: out.Result, proof: proof}, nil
}
