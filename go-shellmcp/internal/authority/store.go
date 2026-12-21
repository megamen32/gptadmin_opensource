package authority

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

const stateName = "state.json"
const guardName = "commit"
const cleanGuard byte = 'C'
const dirtyGuard byte = 'D'
const maxStateBytes = 1 << 20

type localStore struct {
	dir  string
	pins Pins
}

func openLocal(dir string, pins Pins, enabled bool) (*localStore, error) {
	if !enabled {
		return nil, ErrDisabled
	}
	ids, valid := canonicalIDs(pins.Coordinators, 32)
	if !filepath.IsAbs(dir) || !validID(pins.Owner) || !validID(pins.Executor) || !valid || len(ids) == 0 {
		return nil, ErrDenied
	}
	parent, err := os.Lstat(dir)
	if err != nil || !parent.IsDir() || parent.Mode().Perm()&0022 != 0 {
		return nil, ErrDenied
	}
	pins.Coordinators = ids
	l := &localStore{filepath.Join(dir, "owner-policy-fence"), pins}
	err = os.Mkdir(l.dir, 0700)
	created := err == nil
	if err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	err = l.withLock(func() error {
		if created {
			if err := l.write(state{Schema: 1, Pins: pins, Policies: map[string]durablePolicy{}}); err != nil {
				return err
			}
			if err := l.setGuard(cleanGuard, true); err != nil {
				return err
			}
			if err := syncDirectory(l.dir); err != nil {
				return err
			}
			return syncDirectory(dir)
		}
		if err := l.guardReady(); err != nil {
			return err
		}
		_, err := l.read()
		return err
	})
	if err != nil {
		return nil, err
	}
	return l, nil
}

// authenticatedOwner must come from an already authenticated, pinned adapter.
// This foundation is not a wire protocol and does not verify bearer headers.
func (l *localStore) applyPolicy(authenticatedOwner string, p Policy) error {
	if !verifiedOwner(l.pins, authenticatedOwner, p.Owner, p.Executor) || !validID(p.Subject) {
		return ErrDenied
	}
	return l.withState(func(s state) error {
		prior := s.Policies[p.Subject]
		if prior.Version == 0 && len(s.Policies) >= maxSubjects {
			return ErrDenied
		}
		next, change, decision := policyDecision(prior, p)
		if change {
			s.Policies[p.Subject] = next
			if err := l.commit(s); err != nil {
				return err
			}
		}
		return decision
	})
}

func (l *localStore) applyFence(authenticatedOwner string, f Fence) error {
	if !verifiedOwner(l.pins, authenticatedOwner, f.Owner, f.Executor) {
		return ErrDenied
	}
	return l.withState(func(s state) error {
		if s.Roster != nil {
			return ErrDenied
		}
		next, change, decision := fenceDecision(s.Fence, f, l.pins)
		if change {
			s.Fence = next
			if err := l.commit(s); err != nil {
				return err
			}
		}
		return decision
	})
}

// Admit serializes the check and the caller's short local reservation with
// policy and fence writes. reserve must be a durable, bounded journal action,
// not launching a shell or waiting for execution. It must not reenter Local.
// The approved request retains its reservation after an update; there is no
// claim that this fence cancels effects beyond the existing admission point.
func (l *localStore) admit(authenticatedCoordinator string, a Attempt, reserve func() error) error {
	if reserve == nil {
		return ErrDenied
	}
	return l.withState(func(s state) error {
		if !allowAdmission(s, authenticatedCoordinator, a) {
			return ErrDenied
		}
		return reserve()
	})
}

func (l *localStore) withState(fn func(state) error) error {
	return l.withLock(func() error {
		if err := l.guardReady(); err != nil {
			return err
		}
		s, err := l.read()
		if err != nil {
			return err
		}
		if err := syncDirectory(l.dir); err != nil {
			return err
		}
		return fn(s)
	})
}

func (l *localStore) withLock(fn func() error) error {
	info, err := os.Lstat(l.dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return ErrDenied
	}
	lockPath := filepath.Join(l.dir, ".lock")
	if info, err := os.Lstat(lockPath); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return ErrDenied
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	lock := flock.New(lockPath, flock.SetPermissions(0600))
	defer lock.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ok, err := lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil || !ok {
		return ErrDenied
	}
	return fn()
}

func (l *localStore) read() (state, error) {
	var s state
	path := filepath.Join(l.dir, stateName)
	info, err := os.Lstat(path)
	if err != nil {
		return s, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > maxStateBytes {
		return s, ErrDenied
	}
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, maxStateBytes+1))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return s, ErrDenied
	}
	if err := d.Decode(new(any)); err != io.EOF || !validState(s, l.pins) {
		return s, ErrDenied
	}
	return s, nil
}

// A crash or uncertain storage write during a policy or fencing change
// leaves the local authority unavailable. Do not silently restore older grants.
func (l *localStore) commit(s state) error {
	if err := l.setGuard(dirtyGuard, false); err != nil {
		return err
	}
	if err := l.write(s); err != nil {
		return err
	}
	return l.setGuard(cleanGuard, false)
}

func (l *localStore) guardReady() error {
	path := filepath.Join(l.dir, guardName)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() != 1 {
		return ErrDenied
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var value [1]byte
	if _, err := io.ReadFull(f, value[:]); err != nil || value[0] != cleanGuard {
		return ErrDenied
	}
	return nil
}

func (l *localStore) setGuard(value byte, create bool) error {
	flags := os.O_WRONLY
	if create {
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(filepath.Join(l.dir, guardName), flags, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if n, err := f.WriteAt([]byte{value}, 0); err != nil || n != 1 {
		return ErrDenied
	}
	return f.Sync()
}

func (l *localStore) write(s state) error {
	b, err := json.Marshal(s)
	if err != nil || len(b) > maxStateBytes || !validState(s, l.pins) {
		return ErrDenied
	}
	return writePrivateAuthorityState(l.dir, b)
}

func writePrivateAuthorityState(dir string, b []byte) error {
	tmp, err := os.CreateTemp(dir, ".write-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if n, err := tmp.Write(b); err != nil || n != len(b) {
		tmp.Close()
		return ErrDenied
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, stateName)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
