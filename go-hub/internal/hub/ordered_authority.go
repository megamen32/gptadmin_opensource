package hub

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// authorityRecheck is how old the majority's consent to a change may be when
// the change takes effect. A node takes several seconds to lose its role.
const authorityRecheck = time.Second

// authorityChange is what this node stood for before it began to write.
type authorityChange struct {
	held    *orderedObservation
	started time.Time
}

func (s *Server) startAuthorityChange(reader bool) authorityChange {
	change := authorityChange{started: time.Now()}
	if !reader && s.ordered != nil {
		change.held = s.admissionState.Load()
	}
	return change
}

// stillHeld asks the majority once more when a change took long to write.
// A stopped disk gives the role to another node, and what that node grants
// must not compete with what the former coordinator finishes later.
func (s *Server) stillHeld(change authorityChange) error {
	took := time.Since(change.started)
	if change.held == nil || took <= authorityRecheck {
		return nil
	}
	held := func() *orderedObservation { return change.held }
	if err := s.ordered.confirmWriteAs(context.Background(), "auth-still-held", held); err != nil {
		return fmt.Errorf("authority change took %s and was taken back: %w", took.Round(time.Second), err)
	}
	return nil
}

// writeHeldAuthority replaces one authority file, or puts previous back when
// this node lost its role meanwhile. The caller owns s.mu and the store lock.
func (s *Server) writeHeldAuthority(path string, next, previous any, limit int) error {
	change := s.startAuthorityChange(false)
	if err := writeAccessStateJSON(path, next, limit); err != nil {
		return err
	}
	if err := s.stillHeld(change); err != nil {
		return errors.Join(err, writeAccessStateJSON(path, previous, limit))
	}
	return nil
}

// finishAuthorityChangeLocked makes next the local authority, or restores
// previous when this node lost its role while it was writing.
func (s *Server) finishAuthorityChangeLocked(change authorityChange, previous, next authSnapshotState) error {
	if err := writeAccessStateJSON(s.authStatePath(), next, 4096); err != nil {
		return err
	}
	if err := s.stillHeld(change); err != nil {
		if restore := writeAccessStateJSON(s.authStatePath(), previous, 4096); restore != nil {
			return errors.Join(err, restore)
		}
		s.authState = previous
		s.publishAdmissionLocked()
		return err
	}
	s.authState = next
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
