package hub

import (
	"encoding/json"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

// Only an embedded executor can take ownership before a planned stop.
// The Server recovers the response route, never the executable envelope.
type localDrainExecutor interface {
	StageLocalDrain(name, fingerprint string, data []byte) error
	LocalDrainRoutes(func(name, fingerprint, operation string, metadata []byte))
	CancelLocalDrain(id string) error
}

func (s *Server) stageLocalDrain(hook NodeRuntimeCounters) {
	ex, ok := hook.(localDrainExecutor)
	if !ok || s.quorumNode != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.shellJobs {
		if j == nil || j.Status != "queued" || j.StartedAt != 0 || j.DoneAt != 0 || j.drainOperation != "" ||
			j.ToolName != "shell_exec" || j.RequestKey == "" || strings.HasPrefix(j.RequestKey, operationwire.Prefix) || !j.ClientOperation || j.ClientHistory ||
			j.FilesystemACL != nil || len(j.SecretValues) != 0 || j.ApprovalID != "" || j.ParentTaskID != "" ||
			s.taskOwner == nil || j.OwnerID != s.taskOwner.id || j.ReceiptTarget != "shell:"+j.Server {
			continue
		}
		pin := s.localShellIdentityLocked(j.ReceiptTarget)
		if pin == nil {
			continue
		}
		op := sha256Hex([]byte(j.RequestKey))
		payload := shellQueuePayload(j, s.shellRuntimeSettingsLocked())
		payload["operation_id"], payload["durable_offer"], payload["history_record"] = op, true, historyRecord(j)
		s.addConnectionRights(payload, j)
		if s.protectShellOutput(j) {
			key, err := s.receiptOutputKey(j.ID)
			if err != nil {
				continue
			}
			payload["withhold_output"], payload["output_key"] = true, key.PublicKey().Bytes()
		}
		data, err := json.Marshal(payload)
		if err == nil && ex.StageLocalDrain(j.Server, pin.Fingerprint, data) == nil {
			j.drainOperation, j.LocalExecutor, j.ClientHistory = op, pin, true
		}
	}
}

func (s *Server) restoreLocalDrainLocked(hook NodeRuntimeCounters) {
	ex, ok := hook.(localDrainExecutor)
	if !ok || s.quorumNode != nil {
		return
	}
	ex.LocalDrainRoutes(func(name, fingerprint, operation string, metadata []byte) {
		var j shellJob
		pin := s.localShellIdentityLocked("shell:" + name)
		if pin == nil || pin.Fingerprint != fingerprint || operation == "" || json.Unmarshal(metadata, &j) != nil ||
			j.Server != name || j.ReceiptTarget != "shell:"+name || j.ToolName != "shell_exec" || !clientHistoryID(j.ID) || s.shellJobs[j.ID] != nil {
			return
		}
		owner, err := s.ensureTaskOwnerLocked()
		if err != nil {
			return
		}
		j.Status, j.OwnerID, j.LocalExecutor = "queued", owner, pin
		j.drainOperation, j.RequestKey, j.ClientHistory = operation, operation, true
		s.shellJobs[j.ID] = &j
		if s.drainRoutes == nil {
			s.drainRoutes = make(map[string]string)
		}
		s.drainRoutes[operation] = j.ID
	})
}

func (s *Server) localDrainDelivery(target, key string) string {
	op := sha256Hex([]byte(key))
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.shellJobs[s.drainRoutes[op]]; j != nil && j.drainOperation == op && j.ReceiptTarget == target && j.Status == "queued" {
		return j.ID
	}
	return ""
}
