package server

import (
	"context"
	"encoding/json"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

// workerRunIdentity binds a recovery observation to the original admitted
// dispatch, rather than merely to a reused unit name, PID or operation ID.
// Invocation is assigned by the operating system when the worker starts.
type workerRunIdentity struct {
	Operation  string
	Job        string
	Unit       string
	Boot       string
	Invocation string
}

type workerRecovery uint8

const (
	workerOutcomeUnknown workerRecovery = iota
	workerAwaitRunning
	workerReplayTerminal
	// The launch is fenced: the command did not run and no longer can.
	workerNeverStarted
)

type workerSnapshot struct {
	// Terminal must come from the bounded, atomically committed worker result,
	// not from process exit status alone. The collector must validate its
	// contents and require the operation directory's ownership and permissions.
	Terminal workerRunIdentity
	// Running must come from the live service manager, not persisted PID data.
	Running workerRunIdentity
	Active  bool
}

func (id workerRunIdentity) complete() bool {
	return id.Operation != "" && id.Job != "" && id.Unit != "" && id.Boot != "" && id.Invocation != ""
}

// decideWorkerRecovery has no "retry" result. A recovery cannot execute an
// operation. A proven terminal receipt remains valid after a reboot, whereas
// an old running observation is only useful for the currently observed boot.
// An invalid terminal observation must not suppress a proven running worker.
func decideWorkerRecovery(original workerRunIdentity, observed workerSnapshot, currentBoot string) workerRecovery {
	if !original.complete() {
		return workerOutcomeUnknown
	}
	if observed.Terminal == original {
		return workerReplayTerminal
	}
	if currentBoot == original.Boot && observed.Active && observed.Running == original {
		return workerAwaitRunning
	}
	return workerOutcomeUnknown
}

// workerReservation is written under the existing operation journal lock
// BEFORE transport launches anything. PreparedUnit has no invocation until
// the authenticated worker claims it.
type workerReservation struct {
	PreparedUnit  workerRunIdentity
	StartDeadline int64
}

type workerTerminalPayload struct {
	Receipt hub.TaskResult
	// Plain is the unsealed result for the executor's own history and replay
	// journal. It exists on disk only inside the encrypted worker record.
	Plain json.RawMessage    `json:",omitempty"`
	Local *workerLocalOutput `json:",omitempty"`
}

// workerLocalOutput is what the containing Node still has to mask. The raw
// streams exist on disk only inside encrypted worker records: here, or in the
// spool of a stream over the inline limit.
type workerLocalOutput struct {
	Result  shell.Result
	Streams map[string][]byte
}

func (p workerTerminalPayload) plain() any {
	var value any
	if len(p.Plain) == 0 || json.Unmarshal(p.Plain, &value) != nil {
		return nil
	}
	return value
}

func notStartedReceipt(to hub.TaskResult) hub.TaskResult {
	to.Error = map[string]any{"code": "not_started", "message": "the executor stopped before the command started; it did not run", "executed": false}
	return to
}

// Process-local sentinel. It must never enter a receipt or a wire response.
type detachedReceiptPending struct{}

// A repeat through another job may enter after the daemon released its old
// lease but before an independent worker has completed. Poll boundedly under
// the caller context, without recursive immediate retries against the shard.
func (s *Server) waitForDetachedTerminal(ctx context.Context, index byte, op string) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		pending := false
		if err := s.operationShard(index, false, func(_ string, b *operationShard) (bool, error) {
			for _, r := range b.Slots {
				if r.Key == op && r.Worker != nil && r.Expires == 0 {
					pending = true
					break
				}
			}
			return false, nil
		}); err != nil {
			return err
		}
		if !pending {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		if err := s.pruneOperations(index, time.Now()); err != nil {
			return err
		}
	}
}
