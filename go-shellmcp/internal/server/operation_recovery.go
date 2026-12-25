package server

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// DurableWorkerRequested reports the operator's opt-in. The second name is the
// one earlier builds documented for Linux.
func DurableWorkerRequested() bool {
	return os.Getenv("SHELLMCP_DURABLE_WORKER") == "1" || os.Getenv("SHELLMCP_DURABLE_LINUX_WORKER") == "1"
}

// storeRecoveredReceipt publishes what a previous daemon could not. The caller
// commits the journal slot next, so an interruption repeats this harmlessly.
func (s *Server) storeRecoveredReceipt(recovered workerTerminalPayload) error {
	s.recoverHistory(recovered.Receipt, recovered.plain())
	return s.storeProtectedOutbox(recovered.Receipt)
}

func (s *Server) recoveredPortable(recovered workerTerminalPayload) []byte {
	aead, err := s.handoffCipher()
	if err != nil {
		return nil
	}
	sealed, _ := sealPortableReceipt(aead, hub.TaskResult{Result: recovered.plain(), Error: recovered.Receipt.Error, Process: recovered.Receipt.Process, RedactionVersion: recovered.Receipt.RedactionVersion})
	return sealed
}

// recoverHistory finishes the executor's own record of a command whose daemon
// is gone. Without it a client could never read the outcome after a restart.
func (s *Server) recoverHistory(receipt hub.TaskResult, plain any) {
	if s.cfg.OutboxDir == "" || !safeReceiptID(receipt.ID) {
		return
	}
	row, err := s.historyRecord(receipt.ID)
	if err != nil || row.ID != receipt.ID || row.Done != 0 && s.historyComplete(receipt.ID) {
		return
	}
	receipt.Portable = plain
	if plain == nil && len(receipt.SealedOutput) != 0 {
		receipt.SealedOutput = nil
		receipt.Error = map[string]string{"code": "operation_completed_result_unavailable", "message": "operation_completed_result_unavailable"}
	}
	row.Cancelled = receiptCancelled(receipt)
	if err := s.saveHistory(row, receipt); err != nil {
		log.Printf("executor history unavailable: %v", err)
	}
}

// historyRecord reads the record of a command. A crash beside the claims leaves
// none; the offer is still there then and holds the same record.
func (s *Server) historyRecord(id string) (hub.HistoryRow, error) {
	var row hub.HistoryRow
	err := s.readHistoryFile(id+".meta", &row)
	if !errors.Is(err, os.ErrNotExist) {
		return row, err
	}
	offer, offerErr := s.readOffer(filepath.Join(s.cfg.OutboxDir, ".handoff", id+".json"), id)
	if offerErr != nil || offer.Record == nil {
		return row, err
	}
	if err := s.startHistory(id, *offer.Record); err != nil {
		return row, err
	}
	return *offer.Record, nil
}

func receiptCancelled(receipt hub.TaskResult) bool {
	raw, err := json.Marshal([]any{receipt.Error, receipt.Portable, receipt.Result})
	if err != nil {
		return false
	}
	var parts []struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &parts) != nil || len(parts) != 3 {
		return false
	}
	return parts[0].Code == "cancelled" || parts[1].Error == "cancelled" || parts[2].Error == "cancelled"
}

func (s *Server) callbackActive(id string) bool {
	s.callbackMu.Lock()
	defer s.callbackMu.Unlock()
	return s.callbackCancels[id] != nil
}

// resumeClaimedOffer settles an accepted offer whose command a previous daemon
// already claimed. The journal decides alone: the Hub that accepted the command
// may be gone, and asking it again must not be a condition for the answer.
// It reports whether the offer needs nothing else now.
func (s *Server) resumeClaimedOffer(q hub.QueueJob, now time.Time) bool {
	location, _, valid := operationAddress(q.OperationID)
	if !valid {
		return false
	}
	if s.callbackActive(q.ID) {
		return true
	}
	state := func() (claimed, open bool) {
		_ = s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
			for _, r := range b.Slots {
				if r.Key == q.OperationID && r.Job == q.ID {
					claimed, open = true, r.Expires == 0
				}
			}
			return false, nil
		})
		return claimed, open
	}
	claimed, open := state()
	if !claimed {
		return false
	}
	if open {
		if err := s.pruneOperationLocation(location, now); err != nil {
			log.Printf("executor operation recovery job=%s: %v", q.ID, err)
			return true
		}
		if _, open = state(); open {
			s.detachedPending.Store(q.ID, true)
			return true
		}
	}
	s.detachedPending.Delete(q.ID)
	s.finishQueueOffer(q.ID)
	s.releaseDetachedOperation(q.OperationID)
	return true
}

// historyComplete reports whether the executor itself keeps the final record.
func (s *Server) historyComplete(id string) bool {
	if !safeReceiptID(id) {
		return false
	}
	if _, err := os.Stat(filepath.Join(s.historyDir(), id+".result")); err != nil {
		return false
	}
	var row hub.HistoryRow
	return s.readHistoryFile(id+".meta", &row) == nil && row.ID == id && row.Done > 0
}
