package server

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"log"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// connectionKeyOverlap is how long a replaced key still opens commands. They
// were signed and queued before the change.
const connectionKeyOverlap = 2 * time.Minute

// connectionAccess makes this executor the judge of ordinary queued commands.
// In a node the key is the one that its own Hub accepted from the leader, so it
// follows a changed secret. A separate executor has the key its operator pinned.
// An unusable key keeps the judge and refuses queued work.
type connectionAccess struct {
	source func() string
	open   func(ed25519.PublicKey) (*authority.ConnectionRights, error)
	now    func() time.Time

	mu   sync.Mutex
	keys []*connectionKey // the current key first
}

type connectionKey struct {
	text   string
	key    ed25519.PublicKey
	rights *authority.ConnectionRights
	until  time.Time // set once another key has replaced this one
}

// trusted returns the usable keys, or nothing while the Hub has never held a
// signed decision: its leader is older or cannot sign, and the Hub asks it.
func (a *connectionAccess) trusted() []connectionKey {
	text := a.source()
	a.mu.Lock()
	defer a.mu.Unlock()
	if text != "" && (len(a.keys) == 0 || a.keys[0].text != text) {
		next := &connectionKey{text: text}
		if len(a.keys) > 0 {
			a.keys[0].until = a.now().Add(connectionKeyOverlap)
		}
		a.keys = slices.DeleteFunc(a.keys, func(k *connectionKey) bool {
			if k.text == text {
				next = k
			}
			return k.text == text
		})
		next.until = time.Time{}
		a.keys = append([]*connectionKey{next}, a.keys...)
		if err := a.prepare(next); err != nil {
			log.Printf("signed connection rights unusable, queued commands will be refused: %v", err)
		} else {
			log.Printf("signed connection rights required for queued commands key_id=%s", connectionrights.KeyID(next.key))
		}
	}
	a.keys = slices.DeleteFunc(a.keys, func(k *connectionKey) bool { return !k.until.IsZero() && a.now().After(k.until) })
	usable := make([]connectionKey, 0, len(a.keys))
	for _, k := range a.keys {
		if k.rights == nil {
			_ = a.prepare(k) // The disk may work again.
		}
		usable = append(usable, *k)
	}
	return usable
}

func (a *connectionAccess) prepare(k *connectionKey) error {
	key, err := connectionrights.DecodeKey(k.text)
	if err != nil {
		return err
	}
	k.key = key
	k.rights, err = a.open(key)
	return err
}

// signedWith picks the key of a record, by default the current one.
func signedWith(keys []connectionKey, record connectionrights.Record) connectionKey {
	for _, k := range keys {
		if k.rights != nil && connectionrights.Verify(k.key, record) == nil {
			return k
		}
	}
	return keys[0]
}

// connectionRefusal is a decision made before the operation journal: nothing
// was started and the command may be sent again once access is restored.
type connectionRefusal struct{ code, message string }

func (e *connectionRefusal) Error() string { return e.code }

func (e *connectionRefusal) result(to hub.TaskResult) hub.TaskResult {
	to.Error = map[string]any{"code": e.code, "message": e.message, "executed": false}
	return to
}

var (
	errConnectionRevoked     = &connectionRefusal{"access_revoked", "this connection's access was revoked; the command was not started"}
	errConnectionExpired     = &connectionRefusal{"access_rights_expired", "the signed access of this connection has expired and no leading node has renewed it; the command was not started"}
	errConnectionMachine     = &connectionRefusal{"access_machine_denied", "this connection has no access to this machine; the command was not started"}
	errConnectionMissing     = &connectionRefusal{"access_rights_missing", "the command arrived without signed access, probably through a Server that does not send it yet; the command was not started"}
	errConnectionInvalid     = &connectionRefusal{"access_rights_invalid", "the signed access of this connection does not match the key trusted by this machine; the command was not started"}
	errConnectionUnavailable = &connectionRefusal{"access_rights_unavailable", "this machine cannot use its access key or cannot save signed access decisions; the command was not started"}
)

func (s *Server) openConnectionAccess() {
	source := s.cfg.ConnectionRightsSource
	if source != nil && runtime.GOOS == "windows" {
		return // Its files have no owner-only mode; the Hub alone decides.
	}
	if source == nil {
		if s.cfg.ConnectionRightsKey == "" {
			return
		}
		source = func() string { return s.cfg.ConnectionRightsKey }
	}
	s.connectionAccess = &connectionAccess{source: source, now: time.Now, open: func(key ed25519.PublicKey) (*authority.ConnectionRights, error) {
		if s.identity == nil {
			return nil, errors.New("executor identity is unavailable")
		}
		anchor, err := connectionrights.Anchor(key)
		if err != nil {
			return nil, err
		}
		return authority.OpenConnectionRights(filepath.Join(s.cfg.IdentityDir, "connection-rights-"+connectionrights.KeyID(key)), anchor, func(record connectionrights.Record) bool {
			return connectionrights.AllowsMachine(record, s.cfg.Name)
		})
	}}
	s.connectionAccess.trusted()
}

func (s *Server) connectionRightsRequired() bool { return s.connectionAccess != nil }

type connectionOfferKey struct{}

func withConnectionOffer(ctx context.Context, raw json.RawMessage) context.Context {
	return context.WithValue(ctx, connectionOfferKey{}, raw)
}

func connectionDecision(record connectionrights.Record, machine string, at time.Time) error {
	switch {
	case connectionrights.Revoked(record):
		return errConnectionRevoked
	case connectionrights.Expired(record, at):
		return errConnectionExpired
	case !connectionrights.AllowsMachine(record, machine):
		return errConnectionMachine
	}
	return nil
}

func connectionRefusalFor(err error) *connectionRefusal {
	var refusal *connectionRefusal
	switch {
	case errors.As(err, &refusal):
		return refusal
	case errors.Is(err, authority.ErrDenied), errors.Is(err, authority.ErrConflict):
		return errConnectionInvalid
	case errors.Is(err, authority.ErrNotGranted):
		return errConnectionMissing
	}
	return errConnectionUnavailable
}

// connectionClaim runs claim only while the newest signed decision permits this
// command. Work that did not come through the queue keeps its own admission.
func (s *Server) connectionClaim(ctx context.Context, claim func() error) error {
	raw, queued := ctx.Value(connectionOfferKey{}).(json.RawMessage)
	if s.connectionAccess == nil || !queued {
		return claim()
	}
	access := s.connectionAccess
	keys := access.trusted()
	if len(keys) == 0 {
		return claim()
	}
	if keys[0].rights == nil {
		return errConnectionUnavailable
	}
	if len(raw) == 0 {
		return errConnectionMissing
	}
	record, err := connectionrights.Decode(raw)
	if err != nil {
		return errConnectionInvalid
	}
	signed := signedWith(keys, record)
	for _, k := range keys {
		if k.text == signed.text || k.rights == nil {
			continue
		}
		// One leader may know of a refusal that the other one missed.
		newer, known := k.rights.NewerThan(record.Record.Subject, record.Record.Version)
		if known && connectionrights.Revoked(newer) {
			return errConnectionRevoked
		}
		if known && !connectionrights.AllowsMachine(newer, s.cfg.Name) {
			return errConnectionMachine
		}
	}
	var claimed bool
	var claimErr error
	err = signed.rights.Admit(record.Record.Subject, &record, access.now(), func(installed connectionrights.Record) error {
		return connectionDecision(installed, s.cfg.Name, access.now())
	}, func() error {
		claimed, claimErr = true, claim()
		return nil
	})
	if claimed {
		return claimErr
	}
	return connectionRefusalFor(err)
}

// applyConnectionRevocations learns revocations that no command has brought.
func (s *Server) applyConnectionRevocations(value any) {
	items, _ := value.([]any)
	if s.connectionAccess == nil || len(items) == 0 {
		return
	}
	keys := s.connectionAccess.trusted()
	if len(keys) == 0 {
		return
	}
	received := map[*authority.ConnectionRights][]connectionrights.Record{}
	for _, item := range items {
		// Text keeps the signed numbers exact on their way through settings.
		raw, _ := item.(string)
		record, err := connectionrights.Decode([]byte(raw))
		if err != nil || !connectionrights.Revoked(record) {
			log.Print("ignored an invalid signed revocation")
			continue
		}
		if rights := signedWith(keys, record).rights; rights != nil {
			received[rights] = append(received[rights], record)
		}
	}
	for rights, records := range received {
		if err := rights.Announce(records, s.connectionAccess.now()); err != nil {
			log.Printf("signed revocations not saved: %v", err)
		}
	}
}
