package server

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

var errOriginalCommandNotAdmitted = errors.New("original command transport has no executor admission")

const offerEnvBytes = 64 << 10

var errOfferTooLarge = errors.New("offer exceeds existing retry slot budget")

func (s *Server) handoffCipher() (cipher.AEAD, error) {
	if s.identity == nil || len(s.identity.PrivateKey) == 0 {
		return nil, errors.New("executor identity unavailable")
	}
	key := sha256.Sum256(append([]byte("gptadmin-handoff-v1\x00"), s.identity.PrivateKey...))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

type stagedOffer struct {
	hub.QueueJob
	RightsVersion uint64 `json:"local_rights_version,omitempty"`
}

func (s *Server) sealOffer(q hub.QueueJob) ([]byte, error) {
	return s.sealStagedOffer(stagedOffer{QueueJob: q})
}

func (s *Server) sealStagedOffer(q stagedOffer) ([]byte, error) {
	aead, err := s.handoffCipher()
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return append(nonce, aead.Seal(nil, nonce, raw, []byte(q.ID))...), nil
}

func (s *Server) readOffer(path, id string) (hub.QueueJob, error) {
	offer, err := s.readStagedOffer(path, id)
	return offer.QueueJob, err
}

func (s *Server) readStagedOffer(path, id string) (stagedOffer, error) {
	var q stagedOffer
	f, err := os.Open(path)
	if err != nil {
		return q, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (64<<20)+1))
	if err != nil || len(raw) > 64<<20 {
		return q, errors.New("invalid offer size")
	}
	aead, err := s.handoffCipher()
	if err != nil {
		return q, err
	}
	if len(raw) < aead.NonceSize() {
		return q, errors.New("invalid offer")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(id))
	if err != nil {
		return q, err
	}
	if err = json.Unmarshal(plain, &q); err != nil {
		return stagedOffer{}, err
	}
	if !operationwire.OriginalCommandSizeAllowed(q.OriginalCommand) {
		return stagedOffer{}, errOfferTooLarge
	}
	return q, nil
}

// A queue offer is durable before its owner can mark it running.
func (s *Server) stageQueueOffer(q hub.QueueJob) error {
	return s.stageFencedOffer(q, 0)
}

func (s *Server) stageFencedOffer(q hub.QueueJob, version uint64) error {
	if !operationwire.OriginalCommandSizeAllowed(q.OriginalCommand) {
		return errOfferTooLarge
	}
	if len(q.OriginalCommand) != 0 && (!q.DurableOffer || q.ToolName != operationwire.OriginalCommandTool ||
		q.Cmd != "" || q.Cwd != "" || len(q.Arguments) != 0 || len(q.Env) != 0) {
		return errOriginalCommandNotAdmitted
	}
	if !safeReceiptID(q.ID) || q.OperationID == "" || s.cfg.OutboxDir == "" {
		return errors.New("invalid durable offer")
	}
	dir := filepath.Join(s.cfg.OutboxDir, ".handoff")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(s.cfg.OutboxDir, ".retry-capacity.lock"), flock.SetPermissions(0600))
	if err := lock.Lock(); err != nil {
		return err
	}
	defer lock.Unlock()
	path := filepath.Join(dir, q.ID+".json")
	if _, err := os.Stat(path); err == nil {
		old, err := s.readStagedOffer(path, q.ID)
		if err != nil {
			return err
		}
		if old.ID != q.ID || old.RightsVersion != version || old.OperationID != q.OperationID || !bytes.Equal(old.OriginalCommand, q.OriginalCommand) ||
			version != 0 && !sameNativeDelivery(old.QueueJob, q) {
			return errors.New("offer identity conflict")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, err := os.Stat(filepath.Join(s.cfg.OutboxDir, ".replay", q.ID+".json")); err == nil {
		if len(q.OriginalCommand) != 0 {
			return errOriginalCommandNotAdmitted
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	count, err := s.retryCapacityCount()
	if err != nil {
		return err
	}
	if count >= duplicateOutboxLimit {
		return errDispatchBusy
	}
	raw, err := s.sealStagedOffer(stagedOffer{q, version})
	if err != nil {
		return err
	}
	// Only bounded payloads are outside the normal envelope budget.
	limit := replayBytes
	if len(q.OriginalCommand) != 0 {
		limit += base64.StdEncoding.EncodedLen(len(q.OriginalCommand))
	}
	if q.ToolName == "file_transfer" && q.Arguments["action"] == "upload_chunk" {
		data, _ := q.Arguments["data_base64"].(string)
		limit += min(len(data), base64.StdEncoding.EncodedLen(transferChunkLimit))
	}
	limit += environmentAllowance(q.Env) + environmentAllowance(q.Arguments["env"])
	if len(raw) > limit {
		return errOfferTooLarge
	}
	return writeOutboxFile(path, raw)
}

// environmentAllowance is the encoded size of one env copy up to offerEnvBytes.
// An offer carries env twice: parsed and inside the original arguments.
func environmentAllowance(env any) int {
	raw, err := json.Marshal(env)
	if err != nil || string(raw) == "null" {
		return 0
	}
	return min(len(raw), offerEnvBytes)
}

func (s *Server) retryCapacityCount() (int, error) {
	ids := make(map[string]struct{}, duplicateOutboxLimit)
	for _, name := range []string{".handoff", ".replay"} {
		f, err := os.Open(filepath.Join(s.cfg.OutboxDir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return 0, err
		}
		for {
			entries, e := f.ReadDir(64)
			for _, entry := range entries {
				if id, ok := strings.CutSuffix(entry.Name(), ".json"); ok {
					ids[id] = struct{}{}
				}
			}
			if e == io.EOF || len(ids) >= duplicateOutboxLimit {
				break
			}
			if e != nil {
				f.Close()
				return 0, e
			}
		}
		f.Close()
	}
	return len(ids), nil
}

// StageLocalDrain transfers an admitted local command into the executor's
// encrypted offer journal. Only the executor can recover its arguments.
func (s *Server) StageLocalDrain(name, fingerprint string, data []byte) error {
	var q hub.QueueJob
	if s.identity == nil || name != s.identity.Name || fingerprint != s.identity.Fingerprint ||
		json.Unmarshal(data, &q) != nil || originalOffer(q) || q.ToolName != "shell_exec" || q.Record == nil || q.Record.ID != q.ID || !q.DurableOffer {
		return errors.New("invalid embedded executor handoff")
	}
	q.LocalDrain = true
	if err := s.stageQueueOffer(q); err != nil {
		return err
	}
	stored, err := s.readOffer(filepath.Join(s.cfg.OutboxDir, ".handoff", q.ID+".json"), q.ID)
	if err != nil || !stored.LocalDrain || stored.OperationID != q.OperationID {
		return errors.New("embedded executor handoff unavailable")
	}
	return nil
}

func (s *Server) CancelLocalDrain(id string) error {
	if !safeReceiptID(id) || s.cfg.OutboxDir == "" {
		return errors.New("invalid embedded executor handoff")
	}
	dir := filepath.Join(s.cfg.OutboxDir, ".handoff")
	if err := os.Remove(filepath.Join(dir, id+".json")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncReceiptDirectory(dir)
}

func (s *Server) LocalDrainRoutes(visit func(name, fingerprint, operation string, metadata []byte)) {
	if s.identity == nil || s.cfg.OutboxDir == "" {
		return
	}
	dir := filepath.Join(s.cfg.OutboxDir, ".handoff")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !safeReceiptID(id) {
			continue
		}
		q, err := s.readOffer(filepath.Join(dir, entry.Name()), id)
		if err == nil && q.LocalDrain && q.ID == id && q.Record != nil && q.Record.ID == id {
			visit(s.identity.Name, s.identity.Fingerprint, q.OperationID, q.Record.Metadata)
		}
	}
}

func (s *Server) recoverQueueOffers(ctx context.Context) {
	if s.hub == nil || s.cfg.OutboxDir == "" {
		return
	}
	dir := filepath.Join(s.cfg.OutboxDir, ".handoff")
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	entries, err := f.ReadDir(duplicateOutboxLimit + 1)
	if err != nil && err != io.EOF {
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !safeReceiptID(id) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if _, err := os.Stat(filepath.Join(s.cfg.OutboxDir, id+".json")); err == nil {
			s.finishQueueOffer(id)
			continue
		}
		if _, err := os.Stat(filepath.Join(s.cfg.OutboxDir, ".replay", id+".json")); err == nil {
			s.finishQueueOffer(id)
			continue
		}
		offer, err := s.readStagedOffer(path, id)
		q := offer.QueueJob
		if err != nil || q.ID != id || !q.DurableOffer {
			continue
		}
		if originalOffer(q) || offer.RightsVersion != 0 {
			if offer.RightsVersion != 0 {
				_ = s.acceptNativeOffer(ctx, q, offer.RightsVersion)
			}
			continue
		}
		if s.resumeClaimedOffer(q, time.Now()) {
			continue
		}
		if q.LocalDrain && !s.beginQueuePoll() {
			continue
		}
		terminal, err := s.hub.AcceptQueueJob(ctx, s.cfg.Name, q.ID)
		if q.LocalDrain {
			s.endQueuePoll()
		}
		if err != nil {
			continue
		}
		if terminal {
			s.finishQueueOffer(q.ID)
			continue
		}
		if err := s.startPolledJob(ctx, q); err != nil {
			continue
		}
	}
}

func (s *Server) finishQueueOffer(id string) {
	if !safeReceiptID(id) || s.cfg.OutboxDir == "" {
		return
	}
	dir := filepath.Join(s.cfg.OutboxDir, ".handoff")
	if os.Remove(filepath.Join(dir, id+".json")) == nil {
		_ = syncReceiptDirectory(dir)
	}
}

func (s *Server) queueHandoffLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		s.recoverQueueOffers(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
