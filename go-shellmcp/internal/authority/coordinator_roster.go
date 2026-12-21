package authority

import (
	"bytes"
	"cmp"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"time"
)

type Coordinator struct {
	ID        string
	PublicKey ed25519.PublicKey
	Priority  uint32
}

type Roster struct {
	Owner, Executor string
	Version         uint64
	SilenceSeconds  uint64
	Coordinators    []Coordinator
}

type SignedRoster struct {
	Record    Roster
	Signature []byte
}

type durableRoster struct {
	SignedRoster
	Conflict bool
}

func compareCoordinator(a, b Coordinator) int {
	if order := cmp.Compare(a.Priority, b.Priority); order != 0 {
		return order
	}
	return cmp.Compare(a.ID, b.ID)
}

// The owner may remove every coordinator. An empty roster is a revocation.
func RosterSigningBytes(r Roster) ([]byte, error) {
	if !validID(r.Owner) || !validID(r.Executor) || r.Version == 0 || len(r.Coordinators) > 32 ||
		r.SilenceSeconds == 0 || r.SilenceSeconds > math.MaxInt64/uint64(time.Second) {
		return nil, ErrDenied
	}
	r.Coordinators = append([]Coordinator{}, r.Coordinators...)
	for i, c := range r.Coordinators {
		if !validID(c.ID) || len(c.PublicKey) != ed25519.PublicKeySize {
			return nil, ErrDenied
		}
		for _, prev := range r.Coordinators[:i] {
			if c.ID == prev.ID || bytes.Equal(c.PublicKey, prev.PublicKey) {
				return nil, ErrDenied
			}
		}
	}
	slices.SortFunc(r.Coordinators, compareCoordinator)
	return json.Marshal(struct {
		Domain string
		Record Roster
	}{"gptadmin:coordinator-roster:v1", r})
}

func validSignedRoster(p Pins, signed SignedRoster) bool {
	r := signed.Record
	key, err := hex.DecodeString(p.OwnerKeyID)
	if err != nil || len(key) != ed25519.PublicKeySize || r.Owner != p.Owner || r.Executor != p.Executor {
		return false
	}
	wire, err := RosterSigningBytes(r)
	if err != nil || !ed25519.Verify(key, wire, signed.Signature) {
		return false
	}
	for _, c := range r.Coordinators {
		if !slices.Contains(p.Coordinators, c.ID) || bytes.Equal(key, c.PublicKey) {
			return false
		}
	}
	return true
}

func (r *durableRoster) member(id string) (Coordinator, bool) {
	if r != nil && !r.Conflict {
		for _, c := range r.Record.Coordinators {
			if c.ID == id {
				return c, true
			}
		}
	}
	return Coordinator{}, false
}

func validRosterState(s state) bool {
	f := s.Fence
	_, found := s.Roster.member(f.Coordinator)
	return !f.Conflict && (f.Coordinator == "" || f.Epoch > 0 && found) && validSignedRoster(s.Pins, s.Roster.SignedRoster)
}

func rosterDecision(s state, signed SignedRoster) (state, bool, error) {
	next := &durableRoster{SignedRoster: signed}
	if old := s.Roster; old != nil {
		if signed.Record.Version < old.Record.Version {
			return s, false, ErrStale
		}
		if signed.Record.Version == old.Record.Version {
			if old.Conflict {
				return s, false, ErrConflict
			}
			prior, _ := RosterSigningBytes(old.Record)
			incoming, _ := RosterSigningBytes(signed.Record)
			if bytes.Equal(prior, incoming) {
				return s, false, nil
			}
			next.Conflict = true
		}
	}
	// A legacy fence has no roster key binding. Never inherit it by name.
	old, _ := s.Roster.member(s.Fence.Coordinator)
	current, found := next.member(s.Fence.Coordinator)
	if !found || !bytes.Equal(old.PublicKey, current.PublicKey) {
		s.Fence = durableFence{Epoch: s.Fence.Epoch}
	}
	s.Roster = next
	if next.Conflict {
		return s, true, ErrConflict
	}
	return s, true, nil
}

func (a *Admission) ApplyRoster(signed SignedRoster) error {
	if !a.ready() || !validSignedRoster(a.local.pins, signed) {
		return ErrDenied
	}
	return a.local.withState(func(s state) error {
		next, change, decision := rosterDecision(s, signed)
		if change {
			if err := a.local.commit(next); err != nil {
				return err
			}
		}
		return decision
	})
}
