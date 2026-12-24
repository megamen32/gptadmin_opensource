package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// Keep scheduling information ahead of the potentially large result. Existing
// JSON outboxes used sorted map keys with the same order relative to payload.
type outboxReceipt struct {
	Attempts      int               `json:"attempts"`
	NextAttemptAt int64             `json:"next_attempt_at"`
	CreatedAt     int64             `json:"created_at"`
	JobID         string            `json:"job_id"`
	Payload       json.RawMessage   `json:"payload"`
	Replays       []json.RawMessage `json:"replays,omitempty"`
	ReplayGroup   string            `json:"replay_group,omitempty"`
}

func (s *Server) storeOutbox(payload hub.TaskResult) error {
	return s.storeProtectedOutbox(s.protectReceipt(payload))
}

func (s *Server) protectReceipt(payload hub.TaskResult) hub.TaskResult {
	result, resultErr := s.filterOutput(payload.Result, payload.ID)
	failure, failureErr := s.filterOutput(payload.Error, payload.ID)
	if resultErr != nil || failureErr != nil {
		payload.Result = nil
		payload.Error = map[string]any{"code": "receipt_redaction_unavailable", "message": "output withheld"}
	} else {
		payload.Result, payload.Error = result, failure
	}
	return payload
}

func (s *Server) storeProtectedOutbox(payload hub.TaskResult) error {
	if s.cfg.OutboxDir == "" || !safeReceiptID(payload.ID) {
		return errors.New("invalid outbox directory or receipt ID")
	}
	if err := os.MkdirAll(s.cfg.OutboxDir, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	entry := outboxReceipt{JobID: payload.ID, CreatedAt: time.Now().Unix(), Payload: data}
	path := filepath.Join(s.cfg.OutboxDir, payload.ID+".json")
	if err := entry.save(path); err != nil {
		return err
	}
	// A receipt stored again under a known ID starts with a clean schedule: a
	// leftover from its earlier life must neither delay it nor count against it.
	_ = os.Remove(retryPath(path))
	s.forgetOutbox(path)
	s.removeChildTaskCheckpoint(payload.ID)
	return nil
}

func (s *Server) persistDispatchRefusal(id string) error {
	return s.storeOutbox(hub.TaskResult{ID: id, Error: map[string]any{
		"code":     "executor_dispatch_capacity",
		"message":  "the executor receipt journal has no free slots",
		"executed": false,
	}})
}

func (e *outboxReceipt) save(path string) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return writeOutboxFile(path, data)
}

func (s *Server) deliverCallbackResult(payload hub.TaskResult) {
	if s.hub == nil {
		return
	}
	if err := s.storeOutbox(payload); err != nil {
		log.Printf("executor could not persist receipt job=%s: %v", payload.ID, err)
		return
	}
	// The result is durable before the first byte of its POST. A fresh job
	// can deliver immediately even while retry workers wait for another Hub.
	ctx, cancel := s.callbackResultContext()
	defer cancel()
	s.sendOutbox(ctx, payload.ID)
}

func (s *Server) outboxLoop(ctx context.Context) {
	if s.hub == nil || s.cfg.OutboxDir == "" {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	cleanup := time.NewTicker(15 * time.Second)
	defer cleanup.Stop()
	for {
		s.scanChildTaskCheckpoints(ctx)
		s.flushOutbox(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case now := <-cleanup.C:
			if err := s.pruneHistory(now); err != nil {
				log.Printf("executor history cleanup: %v", err)
			}
			if err := s.pruneOperations(byte(now.Unix()/15), now); err != nil {
				log.Printf("executor operation cleanup: %v", err)
			}
			if s.cfg.OperationSequenceV1 {
				if err := s.pruneSequencedOperations(byte(now.Unix()/15), now); err != nil {
					log.Printf("executor sequence cleanup: %v", err)
				}
			}
			s.sweepWorkerStorage(now)
			if err := s.pruneDispatchShard(now); err != nil {
				log.Printf("executor receipt cleanup: %v", err)
			}
		}
	}
}

type outboxRetry struct {
	Route         string `json:"route,omitempty"`
	Attempts      int    `json:"attempts"`
	NextAttemptAt int64  `json:"next_attempt_at"`
	// Refusals counts final refusals in a row. Any other failure starts the
	// count over.
	Refusals int `json:"refusals,omitempty"`
}

// outboxRefusals reads the refusal count of the entry's schedule.
func outboxRefusals(path string) int {
	return readOutboxSchedule(path).Refusals
}

// readOutboxSchedule reads the bounded bytes of the schedule beside a receipt.
func readOutboxSchedule(path string) outboxRetry {
	f, err := os.Open(retryPath(path))
	if err != nil {
		return outboxScheduleOf(nil, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 256))
	return outboxScheduleOf(data, err)
}

// deadLetterOutbox moves a finally refused receipt to the dead-letter directory
// and drops its retry schedule. The payload moves first and its record is
// written only once it is there, so a crash or a failed move cannot leave a
// refusal on record for a receipt that is still in the outbox.
func (s *Server) deadLetterOutbox(path, id string, schedule outboxRetry, failure error, now time.Time) {
	if !outboxKeepAsideFits(id) {
		log.Printf("executor receipt undeliverable job=%s, but its ID leaves no room for a name beside the outbox; it stays in the outbox", id)
		return
	}
	dead := outboxDeadDir(s.cfg.OutboxDir)
	if err := os.MkdirAll(dead, 0o700); err != nil {
		log.Printf("cannot create receipt dead-letter directory: %v", err)
		return
	}
	existing := map[string]bool{}
	if entries, err := os.ReadDir(dead); err != nil {
		// Without knowing what is already kept aside, a move could replace it.
		log.Printf("cannot read receipt dead-letter directory %s: %v", dead, err)
		return
	} else {
		for _, entry := range entries {
			existing[entry.Name()] = true
		}
	}
	keptName, recordName := outboxKeptAsideNames(id, now, existing)
	kept, record := filepath.Join(dead, keptName), filepath.Join(dead, recordName)
	if err := os.Rename(path, kept); err != nil {
		log.Printf("cannot keep undeliverable receipt aside job=%s: %v", id, err)
		return
	}
	s.forgetOutbox(path)
	keptAside := outboxKeptAsideRecord(failure, schedule, now)
	marker, _ := json.Marshal(keptAside)
	if err := writeOutboxFile(record, marker); err != nil {
		// Without its record a kept-aside receipt cannot be told from an operator's copy.
		if back := os.Rename(kept, path); back != nil {
			log.Printf("cannot record undeliverable receipt job=%s: %v; it stays in %s (%v)", id, err, dead, back)
			return
		}
		log.Printf("cannot record undeliverable receipt job=%s, left it in the outbox: %v", id, err)
		return
	}
	_ = os.Remove(retryPath(path))
	s.outboxDeadLettered.Add(1)
	_ = syncReceiptDirectory(dead)
	log.Printf("executor receipt undeliverable job=%s hub_status=%d attempts=%d kept aside in %s", id, keptAside.Status, schedule.Attempts, dead)
}

// outboxOwnReceipt reports whether an outbox entry is a receipt of this
// executor. The file is read once per size and modification time and the answer
// remembered; replacing the file makes it count again. One this executor
// cannot deliver is remembered as such, so neither the flush loop nor a drain
// keeps looking at it.
func (s *Server) outboxOwnReceipt(path, id string, info os.FileInfo) bool {
	size, modTime := info.Size(), info.ModTime().UnixNano()
	s.outboxCheckedMu.Lock()
	remembered, known := s.outboxChecked[path]
	s.outboxCheckedMu.Unlock()
	if known && outboxRemembered(remembered, size, modTime) {
		return remembered.own
	}
	data, readErr := os.ReadFile(path)
	own, looked := outboxInspect(data, readErr, id)
	if looked {
		s.outboxCheckedMu.Lock()
		if s.outboxChecked == nil {
			s.outboxChecked = map[string]outboxChecked{}
		}
		if len(s.outboxChecked) >= 256 {
			clear(s.outboxChecked)
		}
		s.outboxChecked[path] = outboxChecked{size: size, modTime: modTime, own: own}
		s.outboxCheckedMu.Unlock()
	}
	return own
}

func (s *Server) forgetOutbox(path string) {
	s.outboxCheckedMu.Lock()
	delete(s.outboxChecked, path)
	s.outboxCheckedMu.Unlock()
}

// forgetOutboxExcept drops what was learned about entries that are gone.
func (s *Server) forgetOutboxExcept(present map[string]bool) {
	s.outboxCheckedMu.Lock()
	for path := range s.outboxChecked {
		if !present[path] {
			delete(s.outboxChecked, path)
		}
	}
	s.outboxCheckedMu.Unlock()
}

func retryPath(payloadPath string) string {
	return strings.TrimSuffix(payloadPath, ".json") + ".retry"
}

// New retries update only a bounded sidecar. Old envelopes keep their original
// inline schedule until the first new retry, including across upgrades.
func outboxSchedule(path string) (attempts int, next int64, err error) {
	f, err := os.Open(retryPath(path))
	if err == nil {
		defer f.Close()
		var retry outboxRetry
		err = json.NewDecoder(io.LimitReader(f, 256)).Decode(&retry)
		if err == nil {
			return retry.Attempts, retry.NextAttemptAt, nil
		}
	} else if !os.IsNotExist(err) {
		return 0, 0, err
	}
	f, err = os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 4096))
	if _, err = d.Token(); err != nil {
		return
	}
	for d.More() {
		var k json.Token
		if k, err = d.Token(); err != nil {
			return
		}
		switch k {
		case "attempts":
			err = d.Decode(&attempts)
		case "next_attempt_at":
			err = d.Decode(&next)
			return
		case "payload":
			return
		default:
			var unused json.RawMessage
			err = d.Decode(&unused)
		}
		if err != nil {
			return
		}
	}
	return
}

// Each physical owner has an independent retry lane. A dead owner costs one
// bounded request per pass. Poll and first delivery have no dependency on it.
func (s *Server) flushOutbox(ctx context.Context) {
	if s.hub == nil || s.cfg.OutboxDir == "" {
		return
	}
	f, err := os.Open(s.cfg.OutboxDir)
	if err != nil {
		return
	}
	defer f.Close()
	for {
		entries, readErr := f.ReadDir(256)
		groups := map[string][]string{}
		for _, e := range entries {
			if id, ok := strings.CutSuffix(e.Name(), ".retry"); ok && e.Type().IsRegular() && safeReceiptID(id) {
				// A crash after unlinking an acknowledged payload can leave its schedule.
				if _, err := os.Lstat(filepath.Join(s.cfg.OutboxDir, id+".json")); os.IsNotExist(err) {
					_ = os.Remove(filepath.Join(s.cfg.OutboxDir, e.Name()))
				}
				continue
			}
			id, ok := outboxEntryID(e.Name(), e.Type())
			if !ok {
				continue
			}
			group := ""
			if rest, ok := strings.CutPrefix(id, "ot1."); ok {
				group, _, _ = strings.Cut(rest, ".")
			}
			groups[group] = append(groups[group], id)
		}
		var wg sync.WaitGroup
		limit := make(chan struct{}, 4)
		for _, ids := range groups {
			select {
			case <-ctx.Done():
				wg.Wait()
				return
			case limit <- struct{}{}:
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-limit }()
				for _, id := range ids {
					if ctx.Err() != nil {
						return
					}
					if !s.sendOutbox(ctx, id) {
						return
					}
				}
			}()
		}
		wg.Wait()
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return
		}
	}
	s.flushReplayOutbox(ctx)
}

func (s *Server) flushReplayOutbox(ctx context.Context) {
	dir := filepath.Join(s.cfg.OutboxDir, ".replay")
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	entries, err := f.ReadDir(duplicateOutboxLimit + 1)
	if err != nil && err != io.EOF {
		return
	}
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".retry"); ok && safeReceiptID(id) {
			if _, err := os.Stat(filepath.Join(dir, id+".json")); os.IsNotExist(err) {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
			continue
		}
		if id, ok := outboxEntryID(e.Name(), e.Type()); ok {
			if ctx.Err() != nil {
				return
			}
			s.sendOutboxAt(ctx, dir, id)
		}
	}
}

func (s *Server) sendOutbox(ctx context.Context, id string) bool {
	return s.sendOutboxAt(ctx, s.cfg.OutboxDir, id)
}

func (s *Server) sendOutboxAt(ctx context.Context, dir, id string) bool {
	if _, busy := s.outboxSending.LoadOrStore(filepath.Join(dir, id), true); busy {
		return true
	}
	defer s.outboxSending.Delete(filepath.Join(dir, id))
	path := filepath.Join(dir, id+".json")
	previous := readOutboxSchedule(path)
	// An independent Hub can refuse a delivery it never issued. Its backoff
	// must not block the original route sharing this executor's outbox.
	if previous.Route != "" && previous.Route != transferDigest([]byte(s.cfg.HubURL)) {
		previous = outboxRetry{}
	}
	// Judge the entry before its schedule: a file this executor cannot deliver
	// is evidence and must not hold a drain, whatever schedule it carries.
	if info, err := os.Stat(path); err == nil && !s.outboxOwnReceipt(path, id, info) {
		return true
	}
	if outboxDue(previous.NextAttemptAt, time.Now()) {
		return true
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return true
	}
	entry, own := decodeOutboxEntry(data, id)
	if !own {
		// The file changed since it was judged: judge it again on the next pass.
		s.forgetOutbox(path)
		return true
	}
	if outboxDue(entry.NextAttemptAt, time.Now()) {
		return true
	}
	previous.Attempts = max(previous.Attempts, entry.Attempts)
	// Checkpoint each additional ACK before removing the slot's primary receipt.
	if dir == filepath.Join(s.cfg.OutboxDir, ".replay") {
		for len(entry.Replays) > 0 {
			body := entry.Replays[0]
			var replay hub.TaskResult
			if json.Unmarshal(body, &replay) != nil || !safeReceiptID(replay.ID) || replay.OperationID != "" {
				return false
			}
			postCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err = s.hub.PostResultJSON(postCtx, s.cfg.Name, replay.ID, body)
			cancel()
			if err != nil || s.ackDispatch(replay.ID) != nil {
				return false
			}
			entry.Replays = entry.Replays[1:]
			if entry.save(path) != nil {
				return false
			}
			s.outboxDelivered.Add(1)
		}
	}
	// Bound only network time, not the scheduler's ability to poll new work.
	postCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = s.hub.PostResultJSON(postCtx, s.cfg.Name, id, entry.Payload)
	cancel()
	if err == nil {
		// Keep the outbox as replay evidence until the terminal marker is
		// durable. Losing an ACK can cause another POST, never another start.
		if err = s.ackDispatch(id); err != nil {
			log.Printf("cannot commit executor acknowledgement job=%s: %v", id, err)
			return false
		}
		if err = os.Remove(path); err == nil {
			s.finishQueueOffer(id)
			var result hub.TaskResult
			if json.Unmarshal(entry.Payload, &result) == nil {
				_ = s.ackOperation(result)
			}
			_ = os.Remove(retryPath(path))
			s.forgetOutbox(path)
			s.outboxDelivered.Add(1)
			_ = syncReceiptDirectory(dir)
		}
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	now := time.Now()
	schedule := outboxRetryAfter(previous, err, s.computeOutboxBackoff(previous.Attempts+1), now)
	var operation hub.TaskResult
	_ = json.Unmarshal(entry.Payload, &operation)
	if operation.OperationID != "" {
		schedule.Route = transferDigest([]byte(s.cfg.HubURL))
	}
	// A Hub that restarted no longer knows the job. The answer itself is safe in
	// this executor's history, where the client reads it, so the slot may go.
	if operation.OperationID != "" && outboxKeptAside(schedule) && outboxJobForgotten(err) && s.historyComplete(id) {
		if s.ackOperation(operation) == nil && os.Remove(path) == nil {
			s.finishQueueOffer(id)
			_ = os.Remove(retryPath(path))
			s.forgetOutbox(path)
			_ = syncReceiptDirectory(dir)
			return true
		}
	}
	s.outboxRetryFailures.Add(1)
	encoded, _ := json.Marshal(schedule)
	if writeErr := writeOutboxFile(retryPath(path), encoded); writeErr != nil {
		log.Printf("cannot persist receipt retry job=%s: %v", id, writeErr)
		return false
	}
	if dir == s.cfg.OutboxDir && operation.OperationID == "" && outboxKeptAside(schedule) {
		s.deadLetterOutbox(path, id, schedule, err, now)
	}
	return false
}
