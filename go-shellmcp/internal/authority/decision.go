package authority

import (
	"slices"
)

const maxSubjects = 128
const maxRights = 64

type durablePolicy struct {
	Version  uint64
	Rights   []string
	Conflict bool
}

type durableFence struct {
	Epoch       uint64
	Coordinator string
	Conflict    bool
}

type state struct {
	Schema   int
	Pins     Pins
	Policies map[string]durablePolicy
	Fence    durableFence
	Roster   *durableRoster `json:",omitempty"`
}

func validID(s string) bool {
	if len(s) == 0 || len(s) > 96 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == ':') {
			return false
		}
	}
	return true
}

func canonicalIDs(in []string, bound int) ([]string, bool) {
	if len(in) > bound {
		return nil, false
	}
	next := slices.Clone(in)
	slices.Sort(next)
	for i, id := range next {
		if !validID(id) || i > 0 && id == next[i-1] {
			return nil, false
		}
	}
	return next, true
}

func samePins(a, b Pins) bool {
	return a.Owner == b.Owner && a.Executor == b.Executor && a.OwnerKeyID == b.OwnerKeyID && a.CoordinatorBinding == b.CoordinatorBinding && slices.Equal(a.Coordinators, b.Coordinators)
}

func verifiedOwner(pins Pins, authenticated, owner, executor string) bool {
	return authenticated == pins.Owner && owner == pins.Owner && executor == pins.Executor
}

// Decide the complete replacement or durable quarantine for a policy record.
// Older authenticated replays are rejected but cannot revoke a newer record.
func policyDecision(old durablePolicy, p Policy) (next durablePolicy, change bool, decision error) {
	rights, valid := canonicalIDs(p.Rights, maxRights)
	if !valid || p.Version == 0 {
		return old, false, ErrDenied
	}
	if p.Version < old.Version {
		return old, false, ErrStale
	}
	if p.Version == old.Version {
		if old.Conflict {
			return old, false, ErrConflict
		}
		if slices.Equal(old.Rights, rights) {
			return old, false, nil
		}
		old.Conflict, old.Rights = true, nil
		return old, true, ErrConflict
	}
	return durablePolicy{Version: p.Version, Rights: rights}, true, nil
}

func fenceDecision(old durableFence, f Fence, pins Pins) (next durableFence, change bool, decision error) {
	if f.Epoch == 0 || !slices.Contains(pins.Coordinators, f.Coordinator) {
		return old, false, ErrDenied
	}
	if f.Epoch < old.Epoch {
		return old, false, ErrStale
	}
	if f.Epoch == old.Epoch {
		if old.Conflict {
			return old, false, ErrConflict
		}
		if old.Coordinator == f.Coordinator {
			return old, false, nil
		}
		old.Conflict, old.Coordinator = true, ""
		return old, true, ErrConflict
	}
	return durableFence{Epoch: f.Epoch, Coordinator: f.Coordinator}, true, nil
}

func allowAdmission(current state, authenticatedCoordinator string, a Attempt) bool {
	fence := current.Fence
	return (current.Roster != nil) == a.rosterAuthenticated && authorizedSubject(current, a) && a.Epoch > 0 && a.Epoch == fence.Epoch && !fence.Conflict &&
		authenticatedCoordinator == a.Coordinator && a.Coordinator != "" && a.Coordinator == fence.Coordinator
}

func authorizedSubject(current state, a Attempt) bool {
	policy := current.Policies[a.Subject]
	return a.Owner == current.Pins.Owner && a.Executor == current.Pins.Executor &&
		policy.Version > 0 && !policy.Conflict && slices.Contains(policy.Rights, a.Right)
}

func validState(s state, pins Pins) bool {
	if s.Schema != 1 || !samePins(s.Pins, pins) || s.Policies == nil || len(s.Policies) > maxSubjects {
		return false
	}
	f := s.Fence
	if s.Roster != nil {
		if !validRosterState(s) {
			return false
		}
	} else if f.Epoch == 0 && (f.Conflict || f.Coordinator != "") ||
		f.Conflict && f.Coordinator != "" ||
		f.Epoch > 0 && !f.Conflict && !slices.Contains(pins.Coordinators, f.Coordinator) {
		return false
	}
	for subject, policy := range s.Policies {
		ids, ok := canonicalIDs(policy.Rights, maxRights)
		if !validID(subject) || !ok || !slices.Equal(ids, policy.Rights) || policy.Version == 0 || policy.Conflict && len(ids) != 0 {
			return false
		}
	}
	return true
}
