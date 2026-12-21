package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/connectstdio"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/fsacl"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

type pairedOperation struct {
	key, digest string
	taskID      string
	revoked     <-chan struct{}
	private     bool
}

func pairedEffect(grant connectstdio.Grant, call toolCallParams) bool {
	if grant.ManagedRef != "" {
		return true
	}
	// Match the executor's typed decoding, including case-insensitive field names.
	data, _ := json.Marshal(call.Arguments)
	switch call.Name {
	case "file_editor":
		var req fileEditorArgs
		return json.Unmarshal(data, &req) != nil || strings.ToLower(strings.TrimSpace(req.Action)) != "view"
	case "file_transfer":
		var req transferArgs
		return json.Unmarshal(data, &req) != nil || (req.Action != "stat" && req.Action != "list" && req.Action != "download_chunk" && req.Action != "upload_status")
	default:
		return false
	}
}

// The execution path checks the roots again when opening the file. Recovered
// responses must also pass today's path checks, even if the file was deleted.
func pairedPathAllowed(ctx context.Context, call toolCallParams) bool {
	policy, ok := filesystemScopeFromContext(ctx)
	if !ok {
		return false
	}
	data, _ := json.Marshal(call.Arguments)
	if call.Name == "file_transfer" {
		var req transferArgs
		if json.Unmarshal(data, &req) != nil {
			return false
		}
		root, _, err := transferOpen(policy, req.Path, !transferReadAction(req.Action))
		if err != nil {
			return false
		}
		root.Close()
		return true
	}
	var req fileEditorArgs
	if json.Unmarshal(data, &req) != nil || strings.TrimSpace(req.Path) == "" {
		return false
	}
	path, err := filepath.Abs(req.Path)
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "str_replace", "batch_edit":
		root, _, err := policy.Open(path, false)
		if err != nil {
			return false
		}
		root.Close()
	}
	root, rel, err := policy.Open(path, true)
	if err != nil {
		return false
	}
	defer root.Close()
	return fsacl.RejectSymlinkComponents(root, rel) == nil
}

func newPairedOperation(d connectstdio.Delivery, grant connectstdio.Grant, raw, params json.RawMessage, call toolCallParams) (*pairedOperation, error) {
	explicit, err := connectstdio.ExplicitOperationID(raw)
	if err != nil || d.Peer == "" || d.Service == "" || !operationwire.Digest(d.TaskID) || explicit != "" && explicit != d.TaskID {
		return nil, connectstdio.ErrInvalidFrame
	}
	// A replacement approval cannot turn an old task into a fresh effect. Bind
	// it to the digest rather than minting another journal address for that task.
	key, err := operationDigest([]string{"paired-mcp/v1", d.Peer, d.Service, d.TaskID})
	if err != nil {
		return nil, err
	}
	// Preserve full numeric precision while normalizing object order. Include
	// the actual decoded invocation too, including any merged parameter fields.
	var command map[string]any
	decoder := json.NewDecoder(bytes.NewReader(params))
	decoder.UseNumber()
	if decoder.Decode(&command) != nil {
		return nil, connectstdio.ErrInvalidFrame
	}
	delete(command, "_meta")
	digest, err := operationDigest([]any{"tools/call", grant, d.PeerKey, command, call})
	if err != nil {
		return nil, err
	}
	return &pairedOperation{key, digest, d.TaskID, d.Revoked, len(d.PeerKey) != 0}, nil
}

func (op *pairedOperation) active(ctx context.Context) bool {
	select {
	case <-op.revoked:
		return false
	default:
		return ctx.Err() == nil
	}
}

type pairedDecision struct {
	slot     int
	receipt  operationRecord
	conflict bool
}

func decidePairedClaim(slots [operationSlots]operationRecord, op *pairedOperation, seen bool, now int64) pairedDecision {
	decision := pairedDecision{slot: -1}
	for i, r := range slots {
		if r.Key == op.key {
			match := pairedDecision{slot: -1, conflict: r.Digest != op.digest}
			if !match.conflict && r.Expires > now {
				match.receipt = r
			}
			return match
		}
		if !seen && decision.slot < 0 && (r.Key == "" || operationReclaimable(r, now)) {
			decision.slot = i
		}
	}
	return decision
}

// A synchronous paired call has no Hub delivery or outbox. Commit an unknown
// tombstone and a bounded receipt slot together BEFORE invoking the tool. A
// crash, expired slot, late completion or missing receipt can never admit a
// second execution. Only an exact committed result overrides the tombstone.
func (s *Server) pairedInvoke(ctx context.Context, id json.RawMessage, op *pairedOperation, run func() any) any {
	unknown := mcpError(id, -32000, "task_outcome_unknown")
	if op == nil {
		if ctx.Err() != nil {
			return unknown
		}
		return run()
	}
	unknown["error"].(map[string]any)["data"] = map[string]string{"operationID": op.taskID}
	hash := sha256.Sum256([]byte(op.key))
	decision := pairedDecision{slot: -1}
	err := s.operationShard(hash[0], true, func(_ string, b *operationShard) (bool, error) {
		if !op.active(ctx) {
			return false, nil
		}
		now := time.Now()
		decision = decidePairedClaim(b.Slots, op, b.Unknown.match(hash, false), now.UnixNano())
		if decision.slot < 0 {
			return false, nil
		}
		b.Unknown.match(hash, true)
		b.Slots[decision.slot] = operationRecord{Key: op.key, Digest: op.digest, Job: "paired-" + op.key,
			Expires: now.Add(s.cfg.ReplayWindow).UnixNano(), Delivered: true}
		return true, nil
	})
	if err != nil || !op.active(ctx) {
		return unknown
	}
	if decision.conflict {
		return mcpError(id, -32000, "idempotency_conflict")
	}
	if decision.slot < 0 {
		receipt := decision.receipt
		data := receipt.Receipt
		if len(receipt.Portable) != 0 {
			aead, err := s.handoffCipher()
			if err != nil || len(receipt.Portable) < aead.NonceSize() {
				return unknown
			}
			n := aead.NonceSize()
			data, err = aead.Open(nil, receipt.Portable[:n], receipt.Portable[n:], op.aad())
			if err != nil {
				return unknown
			}
		} else if op.private {
			return unknown
		}
		var response map[string]any
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if decoder.Decode(&response) != nil || response == nil || response["jsonrpc"] != "2.0" {
			return unknown
		}
		response["id"] = id
		return response
	}
	response := run()
	if response == nil || !op.active(ctx) {
		return unknown
	}
	// Encrypted receipts are filtered on every delivery by PairedMCP. Without
	// an executor identity only persist an already filtered public response.
	aead, cipherErr := s.handoffCipher()
	safe := response
	if cipherErr != nil {
		if op.private {
			return response
		}
		safe, err = s.filterOutput(response, "")
		if err != nil {
			return mcpError(id, -32603, "output withheld")
		}
	}
	data, err := json.Marshal(safe)
	if err != nil {
		return unknown
	}
	if len(data) > replayBytes {
		return response // Original is available; future retries remain unknown.
	}
	var sealed []byte
	if cipherErr == nil {
		nonce := make([]byte, aead.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return unknown
		}
		sealed = aead.Seal(nonce, nonce, data, op.aad())
		if len(sealed) > replayBytes {
			return response
		}
		data = nil
	}
	stored := false
	err = s.operationShard(hash[0], false, func(_ string, b *operationShard) (bool, error) {
		for i, r := range b.Slots {
			if r.Key == op.key && r.Digest == op.digest && len(r.Receipt) == 0 && len(r.Portable) == 0 {
				b.Slots[i].Receipt = data
				b.Slots[i].Portable = sealed
				b.Slots[i].Expires = time.Now().Add(s.cfg.ReplayWindow).UnixNano()
				stored = true
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil || !stored || !op.active(ctx) {
		return unknown
	}
	return response
}

func (op *pairedOperation) aad() []byte {
	return []byte("paired-mcp/receipt/v1\x00" + op.key + op.digest)
}
