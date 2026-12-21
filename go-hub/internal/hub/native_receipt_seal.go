package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
	operation "github.com/megamen32/gptadmin/go-shellmcp/sdk/operation/v1"
)

const nativeReceiptNamespace = "native-operation-receipt-v1"

var errNativeReceipt = errors.New("native operation receipt unavailable")

// The selector commits to the author. The URI commits to the exact command,
// operation ID and sequence without retaining an executable or signing key.
type nativeReceiptProof struct {
	URI, Domain, Executor string
}

func discardNativeInput(job *shellJob) {
	job.originalCommand, job.quorumPendingSealed = nil, nil
	job.originalCommandStored, job.quorumPendingDigest = [32]byte{}, [32]byte{}
	job.quorumPendingUnmaterialized = false
}

func nativeDispatchProof(row persistedShellTask, original []byte) (nativeReceiptProof, error) {
	op, err := shell.DecodeNativeIngress(original)
	if err != nil || row.Caller == nil || row.ToolName != "shell_exec" || row.ReceiptTarget != "shell:"+row.Server {
		return nativeReceiptProof{}, errNativeReceipt
	}
	c := row.Caller
	selector := SequenceBinding{Subject: c.Subject, Client: c.ClientID, Connection: c.ConnectionID,
		Author: op.Subject[:], Target: row.ReceiptTarget, Machine: row.MachineID}
	ref := operation.Ref{Identity: operation.Identity{Domain: op.Domain, Executor: op.Executor, Author: op.Subject},
		ID: hex.EncodeToString(op.ID[:]), CommandHash: hex.EncodeToString(op.CommandHash[:]), Sequence: op.ClientSequence}
	uri := ref.ReceiptURI()
	id, seq, ok := operation.ReceiptLookup(uri)
	meta := map[string]any{"com.gptadmin/operationID": id, nativeOperationSequenceField: seq}
	claims := map[string]any{"sub": c.Subject, "client_id": c.ClientID, "connection_id": c.ConnectionID}
	binding, err := nativeOperationSequence(meta, claims, true, row.ReceiptTarget, row.MachineID)
	if !ok || err != nil || binding.operation != row.RequestKey || selector.Selector() != row.SequenceAdmissionSelector {
		return nativeReceiptProof{}, errNativeReceipt
	}
	return nativeReceiptProof{uri, op.Domain, op.Executor}, nil
}

// Process information arrives after dispatch. Authenticate it and the terminal
// outcome only on completion, so a running envelope cannot verify as terminal.
func nativeReceiptScope(row persistedShellTask, terminal bool) (string, error) {
	if row.Caller == nil || row.ID == "" || row.StartedAt <= 0 || row.SequenceAdmissionSelector == "" {
		return "", errNativeReceipt
	}
	caller := *row.Caller
	caller.Process = nil
	fields := []any{row.ID, row.OwnerID, row.RequestKey, row.SequenceAdmissionSelector, row.ReceiptTarget,
		row.MachineID, row.Server, row.ToolName, row.CreatedAt, row.StartedAt, caller, terminal}
	if terminal {
		result := mapValue(row.Result)
		if row.Status != "completed" || row.Error != nil || !row.Caller.Process.valid() || row.DoneAt < row.StartedAt ||
			result["returncode"] == nil || result["duration_ms"] == nil || result["error"] != nil {
			return "", errNativeReceipt
		}
		fields = append(fields, row.DoneAt, row.Caller.Process, result["returncode"], result["duration_ms"])
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return "", errNativeReceipt
	}
	return sha256Hex(data), nil
}

func (s *Server) openNativeReceipt(row persistedShellTask, sealed json.RawMessage, terminal bool) (nativeReceiptProof, bool) {
	scope, err := nativeReceiptScope(row, terminal)
	if err != nil || len(sealed) == 0 {
		return nativeReceiptProof{}, false
	}
	plain, err := s.openPendingValue(nativeReceiptNamespace, scope, sealed)
	var proof nativeReceiptProof
	if err != nil || json.Unmarshal(plain, &proof) != nil || proof.Domain == "" || proof.Executor == "" || proof.URI == "" {
		return nativeReceiptProof{}, false
	}
	return proof, true
}

func (s *Server) sealNativeReceipt(row persistedShellTask, job *shellJob) (json.RawMessage, error) {
	if row.SequenceAdmissionSelector == "" || row.StartedAt <= 0 || row.Status != "running" && row.Status != "completed" {
		return nil, nil
	}
	terminal := row.Status == "completed"
	scope, err := nativeReceiptScope(row, terminal)
	if err != nil {
		if terminal {
			return nil, nil // An incomplete result remains readable but cannot prove execution.
		}
		return nil, err
	}
	var proof nativeReceiptProof
	if sealed := job.nativeReceiptSealed; len(sealed) != 0 {
		if !terminal {
			return sealed, nil
		}
		var ok bool
		proof, ok = s.openNativeReceipt(row, sealed, false)
		if !ok {
			// Already terminal or corrupted: never mint replacement evidence.
			return sealed, nil
		}
	} else {
		if terminal || len(job.originalCommand) == 0 && !job.quorumPendingUnmaterialized {
			return nil, nil // Legacy running rows have no authenticated dispatch evidence.
		}
		original := job.originalCommand
		if job.quorumPendingUnmaterialized {
			plain, err := s.openPendingValue(quorumPendingShellNamespace, row.ID, job.quorumPendingSealed)
			var input quorumPendingShellInput
			if err != nil || json.Unmarshal(plain, &input) != nil {
				return nil, errNativeReceipt
			}
			original = input.OriginalCommand
		} else if sha256.Sum256(original) != job.originalCommandStored {
			return nil, errNativeReceipt
		}
		proof, err = nativeDispatchProof(row, original)
		if err != nil {
			return nil, err
		}
	}
	plain, err := json.Marshal(proof)
	if err != nil {
		return nil, errNativeReceipt
	}
	return s.sealPendingValue(nativeReceiptNamespace, scope, plain)
}
