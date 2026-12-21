package authority

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"math"
	"time"
)

// CanonicalRequest is the exact message verified by the existing transport,
// including method, path, timestamp, nonce and body digest.
type CoordinatorProof struct {
	CanonicalRequest []byte
	Signature        []byte
}

func CoordinatorSigningBytes(attempt Attempt, version uint64, canonicalRequest []byte) ([]byte, error) {
	if version == 0 || len(canonicalRequest) == 0 || !validID(attempt.Coordinator) {
		return nil, ErrDenied
	}
	return json.Marshal(struct {
		Domain           string
		Attempt          Attempt
		RosterVersion    uint64
		CanonicalRequest []byte
	}{"gptadmin:coordinator-contact:v1", attempt, version, canonicalRequest})
}

func authenticateContact(s state, request Attempt, proof CoordinatorProof) (Coordinator, bool) {
	c, ok := s.Roster.member(request.Coordinator)
	if !ok || !authorizedSubject(s, request) {
		return Coordinator{}, false
	}
	msg, err := CoordinatorSigningBytes(request, s.Roster.Record.Version, proof.CanonicalRequest)
	return c, err == nil && ed25519.Verify(c.PublicKey, msg, proof.Signature)
}

type coordinatorContact struct {
	epoch uint64
	at    time.Time
}

// A restart starts a fresh silence interval; wall-clock jumps never elect a
// fallback. A request can propose contact only at the observed local epoch.
func coordinatorDecision(s state, candidate Coordinator, epoch uint64, last coordinatorContact, now time.Time) (durableFence, error) {
	f := s.Fence
	if epoch != f.Epoch {
		return f, ErrStale
	}
	if candidate.ID == f.Coordinator {
		return f, nil
	}
	current, active := s.Roster.member(f.Coordinator)
	if active && compareCoordinator(candidate, current) >= 0 && now.Sub(last.at) <= time.Duration(s.Roster.Record.SilenceSeconds)*time.Second {
		return f, ErrDenied
	}
	if f.Epoch == math.MaxUint64 {
		return f, ErrDenied
	}
	return durableFence{Epoch: f.Epoch + 1, Coordinator: candidate.ID}, nil
}

// AdmitOrdered returns the current executor epoch on ErrStale. A successful
// handoff also returns ErrStale: only a newly signed retry may reserve work.
func (a *Admission) AdmitOrdered(request Attempt, proof CoordinatorProof, beforeSwitch func() error, reserve func(Attempt) error) (uint64, error) {
	if !a.ready() || beforeSwitch == nil || reserve == nil {
		return 0, ErrDenied
	}
	var epoch uint64
	err := a.local.withState(func(s state) error {
		candidate, ok := authenticateContact(s, request, proof)
		if !ok {
			return ErrDenied
		}
		now := time.Now()
		epoch = s.Fence.Epoch
		if a.contact.epoch != epoch {
			a.contact = coordinatorContact{epoch, now}
		}
		next, err := coordinatorDecision(s, candidate, request.Epoch, a.contact, now)
		if err != nil {
			return err
		}
		if next != s.Fence {
			if err := beforeSwitch(); err != nil {
				return err
			}
			s.Fence = next
			if err := a.local.commit(s); err != nil {
				return err
			}
			epoch = next.Epoch
			a.contact = coordinatorContact{epoch, now}
			return ErrStale
		}
		request.rosterAuthenticated = true
		if !allowAdmission(s, candidate.ID, request) {
			return ErrDenied
		}
		if err := reserve(request); err != nil {
			return err
		}
		a.contact = coordinatorContact{epoch, now}
		return nil
	})
	return epoch, err
}

// Receipt lookups neither install signed state nor refresh liveness.
func (a *Admission) CheckRosterFile(request Attempt, proof CoordinatorProof, policy SignedPolicy, roster SignedRoster, read func() error) error {
	if !a.ready() || read == nil || request.Right != OrderedFileReplaceRight {
		return ErrDenied
	}
	p := policy.Record
	msg, err := PolicySigningBytes(p)
	if err != nil || p.Subject != request.Subject || p.Owner != request.Owner || p.Executor != request.Executor ||
		!ed25519.Verify(a.key, msg, policy.Signature) || !validSignedRoster(a.local.pins, roster) {
		return ErrDenied
	}
	return a.local.withState(func(s state) error {
		c, ok := authenticateContact(s, request, proof)
		request.rosterAuthenticated = ok
		_, changed, err := policyDecision(s.Policies[p.Subject], p)
		if !ok || changed || err != nil || !bytes.Equal(s.Roster.Signature, roster.Signature) || !allowAdmission(s, c.ID, request) {
			return ErrDenied
		}
		return read()
	})
}
