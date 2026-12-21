package hub

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

var errNativeOriginal = errors.New("bound shell_exec requires a matching signed native original")

type nativeSignedInput struct {
	original []byte
	author   [32]byte
	domain   string
	executor string
	id       string
	sequence string
}

func decodeSignedInput(raw []byte) (nativeSignedInput, map[string]any, error) {
	op, err := shell.DecodeNativeIngress(raw)
	var args map[string]any
	if err != nil || json.Unmarshal(op.Arguments, &args) != nil || validateShellExecArguments(args) != nil {
		return nativeSignedInput{}, nil, errNativeOriginal
	}
	return nativeSignedInput{original: raw, author: op.Subject, domain: op.Domain, executor: op.Executor,
		id: hex.EncodeToString(op.ID[:]), sequence: strconv.FormatUint(op.ClientSequence, 10)}, args, nil
}

// Only verified argv reaches the ordinary Hub policy gates. The queue receives
// the unchanged original, never that projection or a caller-supplied alternative.
func nativeIngressArguments(meta, outer map[string]any, shellExec bool) (map[string]any, nativeSignedInput, error) {
	args, err := nativeSequencedArguments(meta, outer, shellExec)
	if err != nil {
		return nil, nativeSignedInput{}, err
	}
	encoded, present := args["original_b64"]
	if _, bound := meta[nativeSequenceAdmissionSelectorField]; !bound {
		if present && shellExec {
			return nil, nativeSignedInput{}, errNativeOriginal
		}
		return args, nativeSignedInput{}, nil
	}
	text, ok := encoded.(string)
	b64 := base64.StdEncoding.Strict()
	if !ok || text == "" || len(text) > b64.EncodedLen(operationwire.OriginalCommandMaxBytes) {
		return nil, nativeSignedInput{}, errNativeOriginal
	}
	raw, err := b64.DecodeString(text)
	if err != nil || b64.EncodeToString(raw) != text {
		return nil, nativeSignedInput{}, errNativeOriginal
	}
	input, projection, err := decodeSignedInput(raw)
	if err != nil || meta["com.gptadmin/operationID"] != input.id || meta[nativeOperationSequenceField] != input.sequence {
		return nil, nativeSignedInput{}, errNativeOriginal
	}
	if approval, ok := args["approval_id"].(string); ok && len(args) == 2 {
		projection["approval_id"] = approval
	} else if len(args) != 1 {
		return nil, nativeSignedInput{}, errNativeOriginal
	}
	return projection, input, nil
}

// Both locks held. The manifest's selector commits to the author's key as
// well as the OAuth lineage and physical target. The machine digest is not
// itself the server ID that the author signed.
func (s *Server) signedRouteBothLocked(input nativeSignedInput, selector, target, machine string, caller *taskCaller) bool {
	if caller == nil || len(input.original) == 0 {
		return false
	}
	binding := SequenceBinding{Subject: caller.Subject, Client: caller.ClientID, Connection: caller.ConnectionID,
		Author: input.author[:], Target: target, Machine: machine}
	return binding.Selector() == selector && s.nativeRouteBothLocked(input.domain, input.executor, selector, target, machine, caller)
}

func (s *Server) nativeRouteBothLocked(domain, executor, selector, target, machine string, caller *taskCaller) bool {
	snapshot := s.sequenceAdmissionBindings
	if snapshot == nil || snapshot.provisioned == nil || caller == nil || domain != snapshot.provisioned.domain ||
		!snapshot.matches(selector, target, machine, caller) {
		return false
	}
	owner, err := s.executorEnrollmentBothLocked(target)
	if err != nil {
		return false
	}
	if owner != nil {
		return owner.LocalID == executor
	}
	return s.localExecutors[target]["server_id"] == executor
}

func (s *Server) prepareSignedOfferBothLocked(binding nativeOperationSequenceBinding, job *shellJob) bool {
	if job.ToolName != "shell_exec" || binding.target != "shell:"+job.Server || job.ReceiptTarget != binding.target ||
		job.FilesystemACL != nil || job.ClientKey != binding.signed.id || !job.ClientOperation ||
		!s.signedRouteBothLocked(binding.signed, binding.admissionSelector, binding.target, binding.machine, job.Caller) {
		return false
	}
	// ClientOperation and history-suffixed IDs bypass durable pending storage.
	job.ClientKey, job.ClientOperation = "", false
	job.Arguments, job.Cmd, job.Cwd, job.Env, job.Timeout = nil, "", "", nil, 0
	job.originalCommand = binding.signed.original
	return true
}

// Reconstruct the transport from the decrypted original and the persisted
// caller. A restored job cannot borrow another selector or sequence stream.
func (s *Server) signedOfferBothLocked(job *shellJob, target, machine string) bool {
	if job.Caller == nil || len(job.Arguments) != 0 || job.Cmd != "" || job.Cwd != "" || job.Timeout != 0 ||
		len(job.Env) != 0 || job.FilesystemACL != nil || job.ClientKey != "" {
		return false
	}
	input, _, err := decodeSignedInput(job.originalCommand)
	if err != nil || !s.signedRouteBothLocked(input, job.sequenceAdmissionSelector, target, machine, job.Caller) {
		return false
	}
	meta := map[string]any{"com.gptadmin/operationID": input.id, nativeOperationSequenceField: input.sequence}
	claims := map[string]any{"sub": job.Caller.Subject, "client_id": job.Caller.ClientID, "connection_id": job.Caller.ConnectionID}
	binding, err := nativeOperationSequence(meta, claims, s.cfg.OperationSequenceV1, target, machine)
	return err == nil && binding.operation == job.RequestKey
}
