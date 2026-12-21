package hub

import (
	"context"
	"encoding/json"
	"errors"
)

// Pre-1264 enrollments omitted administrative reservations. Only the elected
// writer can fill an absent field on the same approved executor, never replace it.
func (s *Server) migrateOrderedOwnerPinsLocked() error {
	if s.ordered.ownerPinsMigrated || s.ordered.OrderedLwwStore == nil {
		return nil
	}
	for id, parent := range s.agents {
		if parent == nil || !truthyAny(parent.Meta["approved"]) || s.localExecutors[id] != nil {
			continue
		}
		pins := mapValue(parent.Meta["membership_catalog_owners"])
		if len(pins) == 0 || firstString(parent.Meta, "server_id") == "" {
			continue
		}
		record, ok, err := s.ordered.Get(context.Background(), "enrollment", id)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		var row orderedEnrollment
		if err := json.Unmarshal(record.Value, &row); err != nil {
			return err
		}
		meta := row.Agent.Meta
		if _, present := meta["membership_catalog_owners"]; present || row.Agent.AgentID != id || !truthyAny(meta["approved"]) ||
			firstString(meta, "server_id") != firstString(parent.Meta, "server_id") ||
			firstString(meta, "fingerprint") != firstString(parent.Meta, "fingerprint") ||
			firstString(meta, "public_key") != firstString(parent.Meta, "public_key") {
			continue
		}
		meta["membership_catalog_owners"] = cloneMap(pins)
		if err := s.ordered.writable(); err != nil {
			return err
		}
		if err := s.ordered.ReplaceCurrent(record, orderedJSON(row)); err != nil {
			return err
		}
	}
	s.ordered.ownerPinsMigrated = true
	return nil
}

// reconcileOrderedAuthority applies the signed coordinator decision to the
// local auth-continuity generation. The mesh view is the fencing decision, so
// a static reader configuration can safely become writable only while this
// node owns the coordinator role.
func (s *Server) reconcileOrderedAuthority() error {
	if s.ordered == nil || !s.authContinuityEnabled() {
		return nil
	}
	if s.ordered.view().Roles["coordinator"].Owner != s.ordered.id {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authInitialized || s.authState.Pending || s.authState.Generation == 0 {
		return errors.New("ordered auth continuity is not ready")
	}
	if !s.authState.ReadOnly {
		return s.migrateOrderedOwnerPinsLocked()
	}
	if s.authLocalID == "" {
		return errors.New("ordered local auth identity is missing")
	}
	if err := s.ordered.writable(); err != nil {
		return err
	}
	next := s.authState
	next.WriterID = s.authLocalID
	next.ReadOnly = false
	if err := writeAccessStateJSON(s.authStatePath(), next, 4096); err != nil {
		return err
	}
	s.authState = next
	s.publishAdmissionLocked()
	return nil
}
