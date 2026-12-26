package authority

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
)

const v06RightsDirectory = "owner-rights-v06-draft1"
const v06RightsSchema = "bza/internal-json-draft-1/local-rights"

type V06RightsStore struct {
	// Reuse only the existing private filesystem and commit-marker mechanics,
	// never legacy pins, rights, subject names or decisions.
	files  localStore
	anchor originalenvelope.Anchor
}

type v06RightsDisk struct {
	Schema string
	Anchor originalenvelope.Anchor
	Rights map[string]originalenvelope.InstalledRights
}

// OpenV06Rights takes only previously approved local anchor configuration.
// It never loads an anchor from a signed delivery or writes legacy policy.
func OpenV06Rights(dir string, anchor originalenvelope.Anchor, enabled bool) (*V06RightsStore, error) {
	if !enabled {
		return nil, ErrDisabled
	}
	if !filepath.IsAbs(dir) || !validID(anchor.Domain) || !validID(anchor.Executor) || anchor.Owner == (originalenvelope.PublicKey{}) {
		return nil, ErrDenied
	}
	parent, err := os.Lstat(dir)
	if err != nil || !parent.IsDir() || parent.Mode().Perm()&0022 != 0 {
		return nil, ErrDenied
	}
	s := &V06RightsStore{files: localStore{dir: filepath.Join(dir, v06RightsDirectory)}, anchor: anchor}
	err = os.Mkdir(s.files.dir, 0700)
	created := err == nil
	if err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	err = s.files.withLock(func() error {
		if created {
			state := v06RightsDisk{v06RightsSchema, anchor, map[string]originalenvelope.InstalledRights{}}
			raw, err := json.Marshal(state)
			if err != nil {
				return err
			}
			if err := writePrivateAuthorityState(s.files.dir, raw); err != nil {
				return err
			}
			if err := s.files.setGuard(cleanGuard, true); err != nil {
				return err
			}
			if err := syncDirectory(s.files.dir); err != nil {
				return err
			}
			return syncDirectory(dir)
		}
		_, err := s.readLocked()
		return err
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Apply accepts a full owner-signed record addressed to the exact local
// executor. executor is an authenticated local adapter input, not a header.
// The caller cannot supply, replace or inherit the owner anchor.
func (s *V06RightsStore) Apply(executor string, signed originalenvelope.SignedRights) error {
	if s == nil || executor != s.anchor.Executor || s.anchor.Executor == "" {
		return ErrDenied
	}
	signed = cloneV06Rights(signed)
	canonical, err := originalenvelope.AuthenticateRights(s.anchor, signed)
	if err != nil {
		return ErrDenied
	}
	return s.updateV06Rights(signed.Record.Subject, func(prior originalenvelope.InstalledRights) (originalenvelope.InstalledRights, bool, error) {
		return decideV06Rights(prior, signed, canonical)
	})
}

func (s *V06RightsStore) updateV06Rights(subject originalenvelope.PublicKey,
	decide func(originalenvelope.InstalledRights) (originalenvelope.InstalledRights, bool, error),
) error {
	return s.files.withLock(func() error {
		state, err := s.readLocked()
		if err != nil {
			return err
		}
		key := subjectIndex(subject)
		next, change, decision := decide(state.Rights[key])
		if !change {
			return decision
		}
		if _, exists := state.Rights[key]; !exists && len(state.Rights) >= maxSubjects {
			return ErrDenied
		}
		state.Rights[key] = next
		raw, err := json.Marshal(state)
		if err != nil || len(raw) > maxStateBytes {
			return ErrDenied
		}
		if err := s.files.setGuard(dirtyGuard, false); err != nil {
			return err
		}
		if err := writePrivateAuthorityState(s.files.dir, raw); err != nil {
			return err
		}
		if err := s.files.setGuard(cleanGuard, false); err != nil {
			return err
		}
		return decision
	})
}

func decideV06Rights(prior originalenvelope.InstalledRights, signed originalenvelope.SignedRights, canonical []byte) (originalenvelope.InstalledRights, bool, error) {
	switch {
	case signed.Record.Version < prior.CurrentVersion:
		return prior, false, ErrStale
	case signed.Record.Version == prior.CurrentVersion:
		if prior.Conflict {
			return prior, false, ErrConflict
		}
		before, err := originalenvelope.RightsSigningBytes(prior.Record)
		if err != nil {
			return prior, false, ErrDenied
		}
		if bytes.Equal(before, canonical) {
			return prior, false, nil
		}
		prior.Conflict = true
		return prior, true, ErrConflict
	default:
		return originalenvelope.InstalledRights{SignedRights: signed, CurrentVersion: signed.Record.Version}, true, nil
	}
}

// Read is a local snapshot, not an admission lock or a lease. An executor
// must recheck the live snapshot under its actual operation transaction.
func (s *V06RightsStore) Read(executor string, subject originalenvelope.PublicKey) (originalenvelope.InstalledRights, error) {
	var record originalenvelope.InstalledRights
	if s == nil || executor != s.anchor.Executor || s.anchor.Executor == "" || subject == (originalenvelope.PublicKey{}) {
		return record, ErrDenied
	}
	err := s.files.withLock(func() error {
		state, err := s.readLocked()
		if err != nil {
			return err
		}
		var found bool
		record, found = state.Rights[subjectIndex(subject)]
		if !found {
			return ErrDenied
		}
		return nil
	})
	return record, err
}

func (s *V06RightsStore) readLocked() (v06RightsDisk, error) {
	if err := s.files.guardReady(); err != nil {
		return v06RightsDisk{}, err
	}
	return s.readStateLocked()
}

func (s *V06RightsStore) readStateLocked() (v06RightsDisk, error) {
	var state v06RightsDisk
	if err := syncDirectory(s.files.dir); err != nil {
		return state, err
	}
	path := filepath.Join(s.files.dir, stateName)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > maxStateBytes {
		return state, ErrDenied
	}
	f, err := os.Open(path)
	if err != nil {
		return state, ErrDenied
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	if err != nil {
		return state, ErrDenied
	}
	return s.decodeState(raw)
}

func (s *V06RightsStore) decodeState(raw []byte) (v06RightsDisk, error) {
	var state v06RightsDisk
	if len(raw) > maxStateBytes {
		return state, ErrDenied
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&state); err != nil || state.Schema != v06RightsSchema || state.Anchor != s.anchor ||
		state.Rights == nil || len(state.Rights) > maxSubjects {
		return v06RightsDisk{}, ErrDenied
	}
	canonical, err := json.Marshal(state)
	if err != nil || !bytes.Equal(canonical, raw) {
		return v06RightsDisk{}, ErrDenied
	}
	for key, record := range state.Rights {
		if subjectIndex(record.Record.Subject) != key || record.CurrentVersion != record.Record.Version {
			return v06RightsDisk{}, ErrDenied
		}
		if _, err := originalenvelope.AuthenticateRights(s.anchor, record.SignedRights); err != nil {
			return v06RightsDisk{}, ErrDenied
		}
	}
	return state, nil
}

func subjectIndex(subject originalenvelope.PublicKey) string {
	return hex.EncodeToString(subject[:])
}

func cloneV06Rights(r originalenvelope.SignedRights) originalenvelope.SignedRights {
	r.Signature = slices.Clone(r.Signature)
	r.Record.Allow = slices.Clone(r.Record.Allow)
	r.Record.EffectClasses = slices.Clone(r.Record.EffectClasses)
	if r.Record.NotAfter != nil {
		copy := *r.Record.NotAfter
		r.Record.NotAfter = &copy
	}
	return r
}

// WithVerifiedV06Claim holds the exact Rights lock used by Apply while the
// caller journals the verified original operation. The callback must acquire
// only the existing operation journal/slot lock, never Rights again, trigger
// effects, wait for a live operation, or make network requests. Returning
// means the Rights lock is no longer held. A claim error does not imply that
// the claim was never written.
func (s *V06RightsStore) WithVerifiedV06Claim(executor string, now func() time.Time,
	exact originalenvelope.Expected, envelope originalenvelope.Envelope,
	claim func(originalenvelope.Verified) error) error {
	return s.withCurrentRights(executor, exact.Subject, now, func(at time.Time, installed originalenvelope.InstalledRights) (originalenvelope.Verified, error) {
		return originalenvelope.Verify(at, s.anchor, installed, exact, envelope)
	}, claim)
}

// WithNativeClaim shares Apply's lock through the journal write. The command
// can only be constructed by the native signature verifier.
func (s *V06RightsStore) WithNativeClaim(executor string, now func() time.Time, cmd originalenvelope.NativeCommand,
	claim func(originalenvelope.Verified) error) error {
	return s.withCurrentRights(executor, cmd.Operation().Subject, now, func(at time.Time, installed originalenvelope.InstalledRights) (originalenvelope.Verified, error) {
		return cmd.Verify(at, s.anchor, installed)
	}, claim)
}

func (s *V06RightsStore) withCurrentRights(executor string, subject originalenvelope.PublicKey, now func() time.Time,
	verify func(time.Time, originalenvelope.InstalledRights) (originalenvelope.Verified, error), claim func(originalenvelope.Verified) error) error {
	if s == nil || executor == "" || executor != s.anchor.Executor || now == nil || claim == nil {
		return ErrDenied
	}
	return s.files.withLock(func() error {
		state, err := s.readLocked()
		if err != nil {
			return err
		}
		installed, found := state.Rights[subjectIndex(subject)]
		if !found {
			return ErrDenied
		}
		verified, err := verify(now(), installed)
		if err != nil {
			return ErrDenied
		}
		return claim(verified)
	})
}
