package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

const (
	defaultChildInteractionLimit = 512
	defaultChildInteractionBytes = 4 << 20
)

// childInteractionTable is the live side of the saved waiting points.
type childInteractionTable struct {
	mu      sync.Mutex
	held    map[string]struct{}
	watched sync.Map
}

// hold admits one continuation of a waiting point at a time. An answer waits
// for its turn, because it must not be lost; a mere look does not.
func (t *childInteractionTable) hold(ctx context.Context, id string, wait bool) (func(), bool) {
	for {
		if release, held := t.tryHold(id); held || !wait {
			return release, held
		}
		if sleepContext(ctx, 50*time.Millisecond) != nil {
			return nil, false
		}
	}
}

func (t *childInteractionTable) tryHold(id string) (func(), bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, busy := t.held[id]; busy {
		return nil, false
	}
	if t.held == nil {
		t.held = map[string]struct{}{}
	}
	t.held[id] = struct{}{}
	return func() { t.mu.Lock(); delete(t.held, id); t.mu.Unlock() }, true
}

func validChildInteractionID(id string) bool {
	hexed, ok := strings.CutPrefix(id, "q_")
	if !ok || len(hexed) != 32 {
		return false
	}
	_, err := hex.DecodeString(hexed)
	return err == nil && strings.ToLower(hexed) == hexed
}

// childInteractionsReady decides, before a call is made, whether an unfinished
// answer could be kept. Without that the capabilities are not declared at all.
func (s *Server) childInteractionsReady() bool {
	return s.cfg.OutboxDir != "" && s.identity != nil && s.identity.Fingerprint != "" && len(s.identity.PrivateKey) > 0
}

func (s *Server) childInteractionDir() string {
	return filepath.Join(s.cfg.OutboxDir, ".child-interactions")
}

func (s *Server) childTaskWait() time.Duration {
	if s.cfg.ChildTaskWait > 0 {
		return s.cfg.ChildTaskWait
	}
	return 25 * time.Second
}

func (s *Server) childInteractionTTL() time.Duration {
	if s.cfg.ChildInteractionTTL > 0 {
		return s.cfg.ChildInteractionTTL
	}
	return 24 * time.Hour
}

// interactionCaller names the connection a question belongs to. It comes only
// from the authenticated queue envelope, never from tool arguments.
func interactionCaller(ctx context.Context) string {
	task, _ := ctx.Value(executionAuditKey{}).(executionAuditContext)
	field := func(key string) string { value, _ := task.Origin[key].(string); return value }
	encoded, _ := json.Marshal([]string{field("connection_id"), field("client_id"), field("subject")})
	return string(encoded)
}

func (s *Server) createChildInteraction(entry *childInteraction) error {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	now := time.Now()
	entry.ID, entry.Executor = "q_"+hex.EncodeToString(id[:]), s.identity.Fingerprint
	dir := s.childInteractionDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	capacity := flock.New(filepath.Join(s.cfg.OutboxDir, ".child-interactions.lock"), flock.SetPermissions(0o600))
	if err := capacity.Lock(); err != nil {
		return err
	}
	defer capacity.Unlock()
	kept := s.pruneChildInteractions(now)
	if kept >= s.childInteractionLimit() {
		kept -= s.dropFinishedInteractions()
	}
	if kept >= s.childInteractionLimit() {
		return fmt.Errorf("this node already keeps %d unfinished calls (SHELLMCP_CHILD_INTERACTIONS_MAX)", kept)
	}
	return s.writeChildInteraction(entry)
}

func (s *Server) childInteractionLimit() int {
	if s.cfg.ChildInteractionsMax > 0 {
		return s.cfg.ChildInteractionsMax
	}
	return defaultChildInteractionLimit
}

// pruneChildInteractions drops expired files by their age and reports how many
// remain.
func (s *Server) pruneChildInteractions(now time.Time) int {
	entries, err := os.ReadDir(s.childInteractionDir())
	if err != nil {
		return 0
	}
	kept := 0
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) > s.childInteractionTTL() {
			_ = os.Remove(filepath.Join(s.childInteractionDir(), entry.Name()))
			continue
		}
		kept++
	}
	return kept
}

// dropFinishedInteractions makes room at the limit. A finished call is kept
// only for a client that lost its answer; an unfinished one is never dropped,
// nor is an earlier id that leads to it, since a client may hold only that one.
func (s *Server) dropFinishedInteractions() int {
	entries, _ := os.ReadDir(s.childInteractionDir())
	saved := map[string]savedStep{}
	for _, file := range entries {
		if entry, err := s.readChildInteraction(file.Name()); err == nil {
			saved[entry.ID] = savedStep{done: entry.State == interactionDone, next: entry.Next}
		}
	}
	dropped := 0
	for _, file := range entries {
		if !leadsToUnfinished(saved, file.Name()) {
			if os.Remove(filepath.Join(s.childInteractionDir(), file.Name())) == nil {
				dropped++
			}
		}
	}
	return dropped
}

type savedStep struct {
	done bool
	next string
}

func leadsToUnfinished(saved map[string]savedStep, id string) bool {
	for range saved {
		step, ok := saved[id]
		if !ok || !step.done {
			return ok
		}
		id = step.next
	}
	return false
}

func (s *Server) writeChildInteraction(entry *childInteraction) error {
	entry.ExpiresAt = time.Now().Add(s.childInteractionTTL()).UnixMilli()
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if len(raw) > defaultChildInteractionBytes {
		return fmt.Errorf("it is larger than %d bytes", defaultChildInteractionBytes)
	}
	aead, err := s.handoffCipher()
	if err != nil {
		return err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	return writeOutboxFile(filepath.Join(s.childInteractionDir(), entry.ID), aead.Seal(nonce, nonce, raw, []byte("child-interaction/"+entry.ID)))
}

func (s *Server) readChildInteraction(id string) (*childInteraction, error) {
	if !validChildInteractionID(id) || !s.childInteractionsReady() {
		return nil, errors.New("invalid waiting call id")
	}
	aead, err := s.handoffCipher()
	if err != nil {
		return nil, err
	}
	file, err := os.Open(filepath.Join(s.childInteractionDir(), id))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	limit := int64(defaultChildInteractionBytes + aead.NonceSize() + aead.Overhead())
	sealed, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(sealed) < aead.NonceSize() || int64(len(sealed)) > limit {
		return nil, errors.New("invalid saved waiting call")
	}
	raw, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte("child-interaction/"+id))
	if err != nil {
		return nil, err
	}
	var entry childInteraction
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, err
	}
	if entry.ID != id || entry.Executor != s.identity.Fingerprint || time.Now().UnixMilli() > entry.ExpiresAt {
		return nil, errors.New("saved waiting call expired")
	}
	return &entry, nil
}
