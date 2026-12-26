package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"path/filepath"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// connectionAccess makes this executor the judge of ordinary queued commands.
// It exists only when the operator pinned the public key of the leading nodes.
// A configured but unusable key keeps the judge and refuses queued work.
type connectionAccess struct {
	rights *authority.ConnectionRights
	now    func() time.Time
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
	if s.cfg.ConnectionRightsKey == "" {
		return
	}
	access := &connectionAccess{now: time.Now}
	s.connectionAccess = access
	key, err := connectionrights.DecodeKey(s.cfg.ConnectionRightsKey)
	if err == nil && s.identity == nil {
		err = errors.New("executor identity is unavailable")
	}
	if err == nil {
		anchor, anchorErr := connectionrights.Anchor(key)
		if err = anchorErr; err == nil {
			access.rights, err = authority.OpenConnectionRights(filepath.Join(s.cfg.IdentityDir, "connection-rights-"+connectionrights.KeyID(key)), anchor)
		}
	}
	if err != nil {
		log.Printf("signed connection rights unusable, queued commands will be refused: %v", err)
		return
	}
	log.Printf("signed connection rights required for queued commands key_id=%s", connectionrights.KeyID(key))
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
	if access.rights == nil {
		return errConnectionUnavailable
	}
	if len(raw) == 0 {
		return errConnectionMissing
	}
	record, err := connectionrights.Decode(raw)
	if err != nil {
		return errConnectionInvalid
	}
	var claimed bool
	var claimErr error
	err = access.rights.Admit(record.Record.Subject, &record, access.now(), func(installed connectionrights.Record) error {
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
	if s.connectionAccess == nil || s.connectionAccess.rights == nil {
		return
	}
	items, _ := value.([]any)
	var records []connectionrights.Record
	for _, item := range items {
		// Text keeps the signed numbers exact on their way through settings.
		raw, _ := item.(string)
		record, err := connectionrights.Decode([]byte(raw))
		if err != nil || !connectionrights.Revoked(record) {
			log.Print("ignored an invalid signed revocation")
			continue
		}
		records = append(records, record)
	}
	if err := s.connectionAccess.rights.Announce(records, s.connectionAccess.now()); err != nil {
		log.Printf("signed revocations not saved: %v", err)
	}
}
