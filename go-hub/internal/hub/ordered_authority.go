package hub

import (
	"errors"
)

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
		return nil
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
