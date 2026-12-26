package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

// Each shard has fixed slot locks. The shard lock is never held during execution or POST.
const operationSlots = 32
const replayBytes = 16 << 10
const duplicateOutboxLimit = 128
const maxOperationCallbacks = 32

var errOperationOversized = errors.New("oversized operation record")

type operationRecord struct {
	Key, Digest, Job string
	Expires          int64
	Receipt          json.RawMessage    `json:",omitempty"`
	Portable         []byte             `json:",omitempty"`
	Delivered        bool               `json:",omitempty"`
	Worker           *workerReservation `json:",omitempty"`
}
type operationShard struct {
	Slots   [operationSlots]operationRecord
	Unknown dispatchFilter
	Retired map[string]operationRetirement `json:",omitempty"`
}

func readOperationJSON(path string, limit int64, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if int64(len(b)) > limit {
		return errOperationOversized
	}
	return json.Unmarshal(b, v)
}

func (s *Server) operationShard(index byte, create bool, change func(string, *operationShard) (bool, error)) error {
	return s.operationLocationShard(operationLocation{index: index}, create, change)
}

func (s *Server) operationLocationShard(location operationLocation, create bool, change func(string, *operationShard) (bool, error)) error {
	return s.rewriteOperationShard(location, create, change, writeOutboxFile)
}

func (s *Server) rewriteOperationShard(location operationLocation, create bool, change func(string, *operationShard) (bool, error), write func(string, []byte) error) error {
	root := s.cfg.IdentityDir
	if root == "" {
		root = s.cfg.OutboxDir
	}
	if root == "" {
		return errors.New("no executor storage")
	}
	dir := filepath.Join(root, "shellmcp-operations")
	limit := int64(1 << 20)
	if location.sequenced {
		dir = filepath.Join(dir, "sequence-v1")
		limit = 2 << 20
	}
	path := filepath.Join(dir, fmt.Sprintf("%02x", location.index))
	if !create {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return nil
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock := flock.New(path+".lock", flock.SetPermissions(0600))
	if err := lock.Lock(); err != nil {
		return err
	}
	defer lock.Unlock()
	var b operationShard
	if err := readOperationJSON(path, limit, &b); err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(b.Unknown) != 0 && len(b.Unknown) != legacyFilterBytes {
		return errors.New("invalid operation filter")
	}
	if (!location.sequenced && len(b.Retired) != 0) || len(b.Retired) > maxRetiredOperationStreams {
		return errors.New("invalid operation retirement limits")
	}
	for stream, retired := range b.Retired {
		if !operationwire.Digest(stream) || (operationwire.Envelope{Stream: stream}).Shard() != location.index || !retired.valid(maxOperationRetirementRanges) {
			return errors.New("invalid operation retirement record")
		}
	}
	for _, r := range b.Slots {
		address, _, valid := operationAddress(r.Key)
		if (r.Key != "" && (!valid || address != location)) || len(r.Digest) > 64 || !safeOperationJob(r.Job) || len(r.Receipt) > replayBytes || len(r.Portable) > replayBytes {
			return errors.New("invalid operation record")
		}
	}
	dirty, err := change(path, &b)
	if err != nil || !dirty {
		return err
	}
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return write(path, data)
}

func safeOperationJob(id string) bool { return id == "" || safeReceiptID(id) }

// Unstaged duplicates can share an offline slot, within its existing byte budget.
// Staged jobs always retain their own individually recoverable reservation.
func (s *Server) appendOfflineReplay(dir, group, job string, data []byte) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer f.Close()
	entries, err := f.ReadDir(2 * duplicateOutboxLimit)
	if err != nil && err != io.EOF {
		return false, err
	}
	for _, e := range entries {
		id, ok := outboxEntryID(e.Name(), e.Type())
		if !ok {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if _, err := os.Stat(retryPath(path)); err != nil {
			continue
		}
		key := filepath.Join(dir, id)
		if _, busy := s.outboxSending.LoadOrStore(key, true); busy {
			continue
		}
		var entry outboxReceipt
		if readOperationJSON(path, replayBytes, &entry) == nil && entry.JobID == id && entry.ReplayGroup == group {
			for _, body := range entry.Replays {
				var saved struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(body, &saved) == nil && saved.ID == job {
					s.outboxSending.Delete(key)
					return true, nil
				}
			}
			entry.Replays = append(entry.Replays, data)
			if raw, err := json.Marshal(entry); err == nil && len(raw) <= replayBytes {
				err = writeOutboxFile(path, raw)
				s.outboxSending.Delete(key)
				return true, err
			}
		}
		s.outboxSending.Delete(key)
	}
	return false, nil
}

func (s *Server) deliverOperationReplay(out hub.TaskResult, group string) {
	if s.hub == nil || s.cfg.OutboxDir == "" || !safeReceiptID(out.ID) {
		return
	}
	out = s.protectReceipt(out)
	dir := filepath.Join(s.cfg.OutboxDir, ".replay")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	lock := flock.New(filepath.Join(s.cfg.OutboxDir, ".retry-capacity.lock"), flock.SetPermissions(0600))
	if err := lock.Lock(); err != nil {
		return
	}
	if _, err := os.Stat(filepath.Join(dir, out.ID+".json")); !os.IsNotExist(err) {
		lock.Unlock()
		return
	}
	data, err := json.Marshal(out)
	if len(data) > replayBytes {
		out = operationFailure(hub.TaskResult{ID: out.ID}, "operation_completed_result_unavailable")
		data, err = json.Marshal(out)
	}
	_, offerErr := os.Stat(filepath.Join(s.cfg.OutboxDir, ".handoff", out.ID+".json"))
	if !os.IsNotExist(offerErr) {
		group = ""
	}
	if err == nil && group != "" {
		if packed, packErr := s.appendOfflineReplay(dir, group, out.ID, data); packed || packErr != nil {
			lock.Unlock()
			return
		}
	}
	count, countErr := s.retryCapacityCount()
	if countErr != nil || count >= duplicateOutboxLimit && offerErr != nil {
		lock.Unlock()
		return
	}
	if err == nil {
		entry := outboxReceipt{JobID: out.ID, CreatedAt: time.Now().Unix(), Payload: data, ReplayGroup: group}
		err = entry.save(filepath.Join(dir, out.ID+".json"))
	}
	if err != nil {
		lock.Unlock()
		return
	}
	s.finishQueueOffer(out.ID)
	lock.Unlock()
	ctx, cancel := s.callbackResultContext()
	defer cancel()
	s.sendOutboxAt(ctx, dir, out.ID)
}

func operationLease(path string, i int) *flock.Flock {
	return flock.New(fmt.Sprintf("%s.%d.lock", path, i), flock.SetPermissions(0600))
}
func operationFailure(to hub.TaskResult, code string) hub.TaskResult {
	to.Error = map[string]string{"code": code, "message": code}
	return to
}

func dispatchClaimFailure(to hub.TaskResult, err error) hub.TaskResult {
	if errors.Is(err, errDispatchCapacity) {
		to.Error = map[string]any{"code": "executor_dispatch_capacity", "message": "the executor receipt journal has no free slots", "executed": false}
		return to
	}
	return operationFailure(to, "task_outcome_unknown")
}
func completedOperation(r operationRecord, out hub.TaskResult, portable []byte, until time.Time) operationRecord {
	r.Expires = until.UnixNano()
	if data, err := json.Marshal(out); err == nil && len(data) <= replayBytes {
		r.Receipt = data
	}
	r.Portable = portable
	return r
}

func operationReclaimable(r operationRecord, now int64) bool {
	return r.Expires != 0 && r.Expires <= now && r.Delivered
}

func (s *Server) ackOperation(out hub.TaskResult) error {
	if out.OperationID == "" {
		return nil
	}
	location, _, valid := operationAddress(out.OperationID)
	if !valid {
		return errInvalidDispatch
	}
	return s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		for i, r := range b.Slots {
			if r.Key == out.OperationID && r.Job == out.ID && !r.Delivered {
				b.Slots[i].Delivered = true
				return true, nil
			}
		}
		return false, nil
	})
}

func (s *Server) recoverAcknowledgedOperation(r operationRecord) bool {
	if !safeReceiptID(r.Job) || s.cfg.OutboxDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(s.cfg.OutboxDir, r.Job+".json"))
	if !os.IsNotExist(err) {
		return false
	}
	expiry, err := dispatchExpiry(r.Job)
	if err != nil {
		return false
	}
	key := sha256.Sum256([]byte(r.Job))
	ack := false
	err = s.withDispatchBucket(key[0], false, func(b *dispatchBucket) (bool, error) {
		if value, ok := b.Claims[fmt.Sprintf("%x", key)]; ok && value != 0 {
			ack = true
			return false, nil
		}
		if expiry == 0 {
			ack = b.Legacy.match(key, false)
		} else if expiry <= max(time.Now().Unix(), b.Clock) {
			ack = true
		} else if len(b.ACKs) > 0 {
			w := b.ACKs[ackWindowIndex(expiry)]
			ack = expiry <= w.Until && w.Bits.match(key, false)
		}
		return false, nil
	})
	return err == nil && ack
}

// A released slot lock proves the callback owner is gone, not that its command had no effect.
// Preserve ambiguous effects in a fixed-size fail-closed filter, never a TTL retry.
func (s *Server) pruneOperations(index byte, now time.Time) error {
	return s.pruneOperationLocation(operationLocation{index: index}, now)
}

func (s *Server) pruneOperationLocation(location operationLocation, now time.Time) error {
	return s.operationLocationShard(location, false, func(path string, b *operationShard) (bool, error) {
		dirty := false
		for i, r := range b.Slots {
			if r.Expires != 0 && !r.Delivered && s.recoverAcknowledgedOperation(r) {
				b.Slots[i].Delivered = true
				r.Delivered = true
				dirty = true
			}
			if r.Key == "" || r.Expires > now.UnixNano() || r.Expires != 0 && !r.Delivered {
				continue
			}
			if r.Expires == 0 {
				l := operationLease(path, i)
				ok, err := l.TryLock()
				if err != nil {
					return false, err
				}
				if !ok {
					continue
				}
				defer l.Unlock()
				if !safeReceiptID(r.Job) {
					return false, errors.New("bad orphan job")
				}
				if r.Worker != nil {
					recovered, state, workerErr := s.reconcileDetachedOperation(r, now)
					if workerErr != nil {
						return false, workerErr
					}
					switch state {
					case workerAwaitRunning:
						continue
					case workerNeverStarted:
						recovered.Receipt = notStartedReceipt(hub.TaskResult{ID: r.Job, OperationID: r.Key})
						fallthrough
					case workerReplayTerminal:
						if err := s.storeRecoveredReceipt(recovered); err != nil {
							return false, err
						}
						b.Slots[i] = completedOperation(r, recovered.Receipt, s.recoveredPortable(recovered), now.Add(s.cfg.ReplayWindow))
						dirty = true
						continue
					}
				}
				var receipt outboxReceipt
				err = readOperationJSON(filepath.Join(s.cfg.OutboxDir, r.Job+".json"), replayBytes+1024, &receipt)
				var out hub.TaskResult
				if err == nil && receipt.JobID == r.Job && json.Unmarshal(receipt.Payload, &out) == nil && out.ID == r.Job && (!location.sequenced || out.OperationID == r.Key) {
					s.recoverHistory(out, nil)
					b.Slots[i] = completedOperation(r, out, nil, now.Add(s.cfg.ReplayWindow))
					dirty = true
					continue
				}
				if errors.Is(err, errOperationOversized) {
					b.Slots[i].Expires = now.Add(s.cfg.ReplayWindow).UnixNano()
					dirty = true
					continue
				}
				if os.IsNotExist(err) {
					unknown := operationFailure(hub.TaskResult{ID: r.Job, OperationID: r.Key}, "task_outcome_unknown")
					if err := s.storeRecoveredReceipt(workerTerminalPayload{Receipt: s.protectReceipt(unknown)}); err != nil {
						return false, err
					}
					b.Slots[i] = completedOperation(r, unknown, nil, now.Add(s.cfg.ReplayWindow))
					b.Unknown.match(sha256.Sum256([]byte(r.Key)), true)
					dirty = true
					continue
				} else if err != nil {
					return false, err
				}
				b.Unknown.match(sha256.Sum256([]byte(r.Key)), true)
				b.Slots[i] = completedOperation(r, operationFailure(hub.TaskResult{ID: r.Job, OperationID: r.Key}, "task_outcome_unknown"), nil, now.Add(s.cfg.ReplayWindow))
				dirty = true
				continue
			}
			if location.sequenced && !retireSequencedReceipt(b, r) {
				continue
			}
			b.Slots[i] = operationRecord{}
			dirty = true
		}
		return dirty, nil
	})
}

func operationDigest(input any) (string, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// CompletedShellOperation returns only a handle. The caller must authorize
// and read the original receipt through the ordinary history path.
func (s *Server) CompletedShellOperation(op string, payload []byte) string {
	var q hub.QueueJob
	if json.Unmarshal(payload, &q) != nil || q.ToolName != "shell_exec" {
		return ""
	}
	req := shellRequestFromQueueJob(q, s.cfg.SpillDir)
	s.applyDefaults(&req)
	digest, err := operationDigest(shellOperationInput(req))
	if err != nil {
		return ""
	}
	key := sha256.Sum256([]byte(op))
	location, _, valid := operationAddress(op)
	if !valid || location.sequenced {
		return ""
	}
	var id string
	err = s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		now := time.Now().UnixNano()
		if !b.Unknown.match(key, false) {
			for _, r := range b.Slots {
				if r.Key == op && r.Digest == digest && r.Expires > now && len(r.Receipt) != 0 {
					id = r.Job
					break
				}
			}
		}
		return false, nil
	})
	if err != nil {
		return ""
	}
	return id
}

func (s *Server) performOperation(op string, to hub.TaskResult, input any, run func() hub.TaskResult) {
	s.performOperationContext(context.Background(), op, to, input, run)
}

func (s *Server) performOperationContext(ctx context.Context, op string, to hub.TaskResult, input any, run func() hub.TaskResult) {
	s.performObservedOperation(ctx, op, to, input, run, nil, nil)
}

type operationClaimGate func(claim func() error) error

func (s *Server) performObservedOperation(ctx context.Context, op string, to hub.TaskResult, input any, run func() hub.TaskResult, observe func(hub.TaskResult), rebind operationRebind, gates ...operationClaimGate) {
	report := func(out hub.TaskResult) hub.TaskResult {
		s.journalEnd(out, ctx.Err() == context.Canceled)
		if row, ok := ctx.Value(historyKey{}).(*hub.HistoryRow); ok && row.ID == out.ID {
			completed := *row
			completed.Cancelled = ctx.Err() == context.Canceled
			waitHistoryStart(ctx)
			if err := s.saveHistory(completed, out); err != nil {
				log.Printf("executor history unavailable: %v", err)
			}
		}
		if observe != nil {
			observe(out)
		}
		return out
	}
	if op == "" {
		if len(gates) != 0 {
			return // A gated operation must have an existing durable journal address.
		}
		if err := s.connectionClaim(ctx, func() error { return nil }); err != nil {
			s.deliverCallbackResult(report(connectionRefusalFor(err).result(to)))
			return
		}
		s.deliverCallbackResult(report(run()))
		return
	}
	location, envelope, valid := operationAddress(op)
	if !valid || location.sequenced && !s.cfg.OperationSequenceV1 {
		s.deliverOperationReplay(report(operationFailure(to, "invalid_operation_id")), "")
		return
	}
	digest, err := operationDigest(input)
	if err != nil {
		s.deliverOperationReplay(report(operationFailure(to, "invalid_operation_payload")), "")
		return
	}
	key := sha256.Sum256([]byte(op))
	var lease, waiting *flock.Flock
	var replay hub.TaskResult
	var portable []byte
	var original bool
	slot := -1
	capacity := false
	claimShard := s.operationLocationShard
	if len(gates) != 0 {
		if len(gates) != 1 || gates[0] == nil {
			return
		}
		claimShard = func(location operationLocation, create bool, change func(string, *operationShard) (bool, error)) error {
			return gates[0](func() error {
				return s.operationLocationShard(location, create, change)
			})
		}
	}
	// A revocation and this claim share one lock: whichever is first, wins.
	claimPermitted := claimShard
	claimShard = func(location operationLocation, create bool, change func(string, *operationShard) (bool, error)) error {
		return s.connectionClaim(ctx, func() error { return claimPermitted(location, create, change) })
	}
	err = claimShard(location, true, func(path string, b *operationShard) (bool, error) {
		now := time.Now().UnixNano()
		dirty := false
		if location.sequenced && b.Retired[envelope.Stream].tooOld(envelope.Sequence) {
			replay = operationFailure(to, "TOO_OLD")
			return false, nil
		}
		if b.Unknown.match(key, false) {
			replay = operationFailure(to, "task_outcome_unknown")
			return false, nil
		}
		for i, r := range b.Slots {
			if location.sequenced && r.Key != "" {
				prev, _ := operationwire.Parse(r.Key)
				sameSequence := prev.Stream == envelope.Stream && prev.Sequence == envelope.Sequence
				if prev.Stream == envelope.Stream && prev.Request == envelope.Request && !sameSequence {
					replay = operationFailure(to, "idempotency_conflict")
					return dirty, nil
				}
				if operationReclaimable(r, now) && retireSequencedReceipt(b, r) {
					b.Slots[i] = operationRecord{}
					r = operationRecord{}
					dirty = true
					if sameSequence {
						replay = operationFailure(to, "TOO_OLD")
						return true, nil
					}
				} else if sameSequence && r.Key != op {
					replay = operationFailure(to, "idempotency_conflict")
					return dirty, nil
				}
			}
			if r.Key == "" || !location.sequenced && r.Expires != 0 && r.Expires <= now && r.Job != to.ID {
				if slot < 0 {
					if r.Key == "" || operationReclaimable(r, now) {
						slot = i
					}
				}
				continue
			}
			if r.Key != op {
				continue
			}
			native, signed := input.(nativeJournalInput)
			switch {
			case r.Digest != digest && !(signed && native.matches(r)):
				replay = operationFailure(to, "idempotency_conflict")
			case r.Expires == 0:
				waiting = operationLease(path, i)
				original = r.Job == to.ID
			case len(r.Receipt) == 0:
				replay = operationFailure(to, "operation_completed_result_unavailable")
			case signed:
				// Only the gated reader may recover the signed receipt or its
				// scoped portable result. Never relabel the original error.
				original = r.Job == to.ID
			default:
				original = r.Job == to.ID
				portable = r.Portable
				if err := json.Unmarshal(r.Receipt, &replay); err != nil {
					return false, err
				}
				replay.ID, replay.TraceID, replay.TraceParent = to.ID, to.TraceID, to.TraceParent
			}
			return dirty, nil
		}
		if slot < 0 {
			capacity = true
			return false, errors.New("operation journal full")
		}
		l := operationLease(path, slot)
		ok, err := l.TryLock()
		if err != nil || !ok {
			return false, errors.New("operation slot unavailable")
		}
		lease = l
		b.Slots[slot] = operationRecord{Key: op, Digest: digest, Job: to.ID}
		return true, nil
	})
	if lease != nil {
		defer lease.Unlock()
	}
	var refusal *connectionRefusal
	if errors.As(err, &refusal) {
		s.deliverOperationReplay(report(refusal.result(to)), op)
		return
	}
	if err != nil {
		// A refused Rights gate is not a terminal operation. Keep the sealed
		// handoff; no generic replay may acknowledge an unverified claim.
		if !capacity && len(gates) == 0 {
			s.deliverOperationReplay(report(operationFailure(to, "operation_journal_unavailable")), op)
		}
		return
	}
	if waiting != nil {
		ok, err := waiting.TryLockContext(ctx, 100*time.Millisecond)
		if err != nil || !ok {
			if !original && len(gates) == 0 {
				s.deliverOperationReplay(report(operationFailure(to, "task_outcome_unknown")), op)
			}
			return
		}
		waiting.Unlock()
		if err := s.pruneOperationLocation(location, time.Now()); err != nil {
			if len(gates) == 0 {
				s.deliverOperationReplay(report(operationFailure(to, "operation_journal_unavailable")), op)
			}
			return
		}
		if original || len(gates) != 0 {
			return
		}
		if err := s.waitForDetachedTerminal(ctx, key[0], op); err != nil {
			code := "operation_journal_unavailable"
			if ctx.Err() != nil {
				code = "task_outcome_unknown"
			}
			s.deliverOperationReplay(report(operationFailure(to, code)), op)
			return
		}
		s.performObservedOperation(ctx, op, to, input, run, observe, rebind, gates...)
		return
	}
	if lease == nil {
		if len(gates) != 0 {
			// The gated adapter reads the committed original itself. Never
			// relabel a signed operation's receipt for another delivery.
			if !original && replay.Error != nil {
				report(replay)
			}
			return
		}
		if original {
			return
		}
		if replay.ID != to.ID {
			replay.ID = to.ID
		}
		// Another delivery of the same operation gets the stored result sealed for itself.
		if rebind != nil && len(portable) != 0 {
			aead, cipherErr := s.handoffCipher()
			plain, openErr := openPortableReceipt(aead, portable)
			if sealed, err := rebind(plain); cipherErr == nil && openErr == nil && err == nil {
				replay = sealed
				replay.Portable = plain.Result
			}
		}
		replay.OperationID = ""
		s.deliverOperationReplay(report(replay), op)
		return
	}
	rawResult := run()
	if _, deferred := rawResult.Error.(detachedReceiptPending); deferred {
		// The separate worker owns the live effect and the operation journal
		// still points at it. Reconciliation, not this daemon, owns completion.
		return
	}
	out := s.protectReceipt(report(rawResult))
	out.OperationID = op
	var stored []byte
	claim, native := input.(nativeJournalInput)
	if native {
		// Native delivery is reconstructed from the committed slot. Publishing
		// an outbox first would let its background sender outrun the commit.
		if data, err := json.Marshal(out); err != nil || len(data) > replayBytes {
			out = operationFailure(hub.TaskResult{ID: to.ID, OperationID: op}, "operation_completed_result_unavailable")
		} else if claim.replayScope != "" && len(out.SealedOutput) != 0 && out.Error == nil {
			if aead, err := s.handoffCipher(); err == nil {
				stored, _ = sealPortableReceiptFor(aead, hub.TaskResult{Result: out.Portable, Process: out.Process, RedactionVersion: out.RedactionVersion}, claim.replayScope)
			}
		}
	} else {
		if aead, cipherErr := s.handoffCipher(); cipherErr == nil {
			stored, _ = sealPortableReceipt(aead, hub.TaskResult{Result: out.Portable, Error: out.Error, Process: out.Process, RedactionVersion: out.RedactionVersion})
		}
		out.Portable = nil
		if err := s.storeProtectedOutbox(out); err != nil {
			return
		}
	}
	err = s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		r := b.Slots[slot]
		if r.Job != to.ID || r.Key != op {
			return false, errors.New("operation claim lost")
		}
		b.Slots[slot] = completedOperation(r, out, stored, time.Now().Add(s.cfg.ReplayWindow))
		return true, nil
	})
	if native {
		return
	}
	if err == nil && s.hub != nil {
		ctx, cancel := s.callbackResultContext()
		defer cancel()
		s.sendOutbox(ctx, to.ID)
	}
	if err == nil {
		// The answer does not wait for this. The journal already marks the
		// command finished, so an offer left by a crash is only removed again.
		s.finishQueueOffer(out.ID)
	}
}

// Gate the legacy dispatch claim inside the durable operation lease. A crash
// between claims is then reconciled as unknown, never admitted as a new job.
func (s *Server) startOperationDispatch(ctx context.Context, op, id string, accepted bool, run func(context.Context)) (bool, error) {
	if op == "" {
		seen, err := s.startBoundCallback(id, accepted, run)
		if errors.Is(err, errDispatchBusy) && accepted {
			return false, s.finishPolledAdmission(ctx, id, run)
		}
		return seen, err
	}
	if location, _, valid := operationAddress(op); !valid || location.sequenced && (!accepted || !s.cfg.OperationSequenceV1) {
		return false, errInvalidDispatch
	}
	if !safeReceiptID(id) {
		return false, errInvalidDispatch
	}
	if !accepted {
		return false, errDispatchBusy
	}
	s.callbackMu.Lock()
	if s.callbackClosed || (s.queueDraining && !accepted) {
		s.callbackMu.Unlock()
		return false, errors.New("executor is stopping")
	}
	if s.callbackCancels[id] != nil {
		s.callbackMu.Unlock()
		return true, nil
	}
	if s.operationCallbacks >= maxOperationCallbacks {
		s.callbackMu.Unlock()
		return false, errDispatchBusy
	}
	s.operationCallbacks++
	runCtx, finish, _ := s.beginCallbackLocked(id, accepted)
	s.callbackMu.Unlock()
	go func() {
		defer func() { s.callbackMu.Lock(); s.operationCallbacks--; s.callbackMu.Unlock(); finish() }()
		run(runCtx)
	}()
	return false, nil
}

func (s *Server) claimOperationDispatch(ctx context.Context, id string) error {
	// An accepted callback waits for the journal, not the short maintenance timeout.
	seen, err := s.updateDispatchWithRefusal(ctx, id, time.Time{}, false, nil)
	if err != nil {
		return err
	}
	if seen {
		return errors.New("dispatch already claimed")
	}
	waitHistoryStart(ctx)
	return nil
}
