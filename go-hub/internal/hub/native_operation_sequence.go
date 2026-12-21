package hub

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

const nativeOperationSequenceField = "com.gptadmin/operationSequence"

type nativeOperationSequenceKey struct{}
type nativeOperationSequenceBinding struct {
	target            string
	machine           string
	operation         string
	admissionSelector string
	signed            nativeSignedInput
}

// This receives authenticated claims and an enrolled machine binding from the
// caller. Client metadata can supply a counter and operation ID, not a scope.
func nativeOperationSequence(meta, claims map[string]any, enabled bool, target, machine string) (nativeOperationSequenceBinding, error) {
	raw, present := meta[nativeOperationSequenceField]
	if !present {
		return nativeOperationSequenceBinding{}, nil
	}
	if !enabled || !strings.HasPrefix(target, "shell:") || machine == "" {
		return nativeOperationSequenceBinding{}, errors.New("sequenced operations require an enabled native ShellMCP route and verified executor")
	}
	if _, supplied := meta["com.gptadmin/operationID"]; !supplied {
		return nativeOperationSequenceBinding{}, errors.New("operationSequence requires operationID")
	}
	key, err := nativeOperationKey(meta, claims)
	if err != nil {
		return nativeOperationSequenceBinding{}, err
	}
	decimal, ok := raw.(string)
	seq, valid := operationwire.Sequence(decimal)
	if !ok || !valid {
		return nativeOperationSequenceBinding{}, errors.New("operationSequence must be canonical positive decimal text")
	}
	scope, _ := json.Marshal([]string{"operation-sequence-v1", firstString(claims, "sub"), firstString(claims, "client_id"), firstString(claims, "connection_id"), target, machine})
	return nativeOperationSequenceBinding{target: target, machine: machine, admissionSelector: firstString(meta, nativeSequenceAdmissionSelectorField), operation: (operationwire.Envelope{
		Stream: sha256Hex(scope), Sequence: seq, Request: sha256Hex([]byte(key)),
	}).String()}, nil
}

const nativeSequencedArgumentsField = "com.gptadmin/sequencedArguments"

// An older Hub must see no executable arguments, even if it silently ignores
// unknown MCP metadata. The new Hub unwraps before normal authorization.
func nativeSequencedArguments(meta, outer map[string]any, shellExec bool) (map[string]any, error) {
	_, sequenced := meta[nativeOperationSequenceField]
	selector, selectorPresent := meta[nativeSequenceAdmissionSelectorField]
	wrapped, wrappedPresent := outer[nativeSequencedArgumentsField]
	bound, boundPresent := outer[nativeBoundSequencedArgumentsField]
	if !sequenced && !wrappedPresent && !selectorPresent && !boundPresent {
		return outer, nil
	}
	if selectorPresent || boundPresent {
		id, stringID := selector.(string)
		args, object := bound.(map[string]any)
		if sequenced && shellExec && !wrappedPresent && len(outer) == 1 && stringID && validSequenceAdmissionSelector(id) && object && args != nil {
			return args, nil
		}
		return nil, errors.New("bound sequence requires its selector and bound arguments")
	}
	if args, ok := wrapped.(map[string]any); sequenced && shellExec && len(outer) == 1 && ok && args != nil {
		return args, nil
	}
	return nil, errors.New("sequenced native shell_exec requires exactly one sequencedArguments object and its operationSequence metadata")
}

const sequenceExecutorUnverified = "sequence_executor_unverified"

func parseSequenceExecutorPins(raw string) map[string]string {
	var pins map[string]string
	if raw == "" || rejectDuplicateJSONKeys([]byte(raw)) != nil || json.Unmarshal([]byte(raw), &pins) != nil {
		return nil
	}
	for target, pin := range pins {
		if !strings.HasPrefix(target, "shell:") || target != "shell:"+canonicalShellQueueName(strings.TrimPrefix(target, "shell:")) || target == "shell:" ||
			len(pin) != 65 || !strings.HasPrefix(pin, "h") || strings.ToLower(pin) != pin {
			return nil
		}
		if _, err := hex.DecodeString(pin[1:]); err != nil {
			return nil
		}
	}
	return pins
}

// Both locks must be held. Do not treat a public registry projection or a
// credential supplied with the command as authoritative physical enrollment.
func (s *Server) sequenceExecutorIdentityBothLocked(target, machine string) string {
	pinMachine := s.cfg.OperationSequenceExecutorPins[target]
	if snapshot := s.sequenceAdmissionBindings; snapshot != nil && snapshot.provisioned != nil {
		if expected, bound := snapshot.provisioned.executors[target]; bound {
			pinMachine = expected
		}
	}
	if !s.cfg.OperationSequenceV1 || machine == "" || pinMachine != machine {
		return ""
	}
	owner, err := s.executorEnrollmentBothLocked(target)
	if err != nil {
		return ""
	}
	if owner != nil {
		if !owner.bound() || owner.State != nodeStateReady {
			return ""
		}
		if targetIdentityFromPhysical("h", owner.LocalID, owner.LocalFingerprint, "") == machine {
			return machine
		}
		return ""
	}
	pin := s.localExecutors[target]
	if pin["public_key"] != "" && targetIdentityFromPhysical("h", pin["server_id"], pin["fingerprint"], "") == machine {
		return machine
	}
	return ""
}

func sequenceExecutorRefusal() map[string]any {
	return map[string]any{"status": "failed", "error": map[string]any{"code": sequenceExecutorUnverified}, "executed": false}
}
