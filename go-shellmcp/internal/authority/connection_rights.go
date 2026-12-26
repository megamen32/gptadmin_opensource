package authority

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
)

// ErrNotGranted means that no signed decision is known for this subject.
var ErrNotGranted = errors.New("no signed rights are known for this subject")

var errConnectionCapacity = errors.New("no room to remember another live connection")

const (
	// Two clocks may disagree by this much before an expired record is forgotten.
	connectionRightsSkew = 10 * time.Minute
	// A loaded disk can hold a neighbour's write for seconds. Waiting is safer
	// than refusing a permitted command.
	connectionRightsLockWait = 10 * time.Second
	// Announced revocations of connections that never worked here may fill only
	// this much, so replacing hundreds of keys cannot refuse a live connection.
	maxAnnouncedSubjects = maxSubjects / 2
)

// ConnectionRights keeps the newest signed decision per connection. It shares
// the record, version order and crash-safe files of V06RightsStore. Commands
// share the lock and only an update takes it alone, so concurrent commands do
// not wait for each other's journal writes.
type ConnectionRights struct {
	store  *V06RightsStore
	allows func(originalenvelope.SignedRights) bool
	mu     sync.RWMutex
	state  v06RightsDisk
	loaded os.FileInfo
}

// OpenConnectionRights opens the memory of one signing key. allows tells
// whether a decision admits work on this machine.
func OpenConnectionRights(dir string, anchor originalenvelope.Anchor, allows func(originalenvelope.SignedRights) bool) (*ConnectionRights, error) {
	if !filepath.IsAbs(dir) || allows == nil {
		return nil, ErrDenied
	}
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	files := localStore{dir: filepath.Join(dir, v06RightsDirectory)}
	access := &ConnectionRights{store: &V06RightsStore{files: files, anchor: anchor}, allows: allows}
	if info, err := os.Lstat(files.dir); err == nil && info.IsDir() {
		err := access.locked((*flock.Flock).TryLockContext, func() error { _, err := access.load(); return err })
		if err != nil {
			return nil, err
		}
	}
	store, err := OpenV06Rights(dir, anchor, true)
	if err != nil {
		return nil, err
	}
	access.store = store
	return access, nil
}

// repair makes the memory usable after a crash or a failed write. The lock
// shows that no writer is alive. The file is only ever replaced as a whole, so
// it holds the state before or after the cut update, and no command was
// admitted on an update that did not finish: the Hub brings that decision
// again. Only a missing file or one read in full and found damaged starts
// empty. A failed read keeps it for the next attempt.
func (c *ConnectionRights) repair() error {
	files := c.store.files
	saved, err := os.ReadFile(c.statePath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		_, err = c.store.decodeState(saved)
	}
	if err != nil {
		log.Printf("saved access decisions are damaged and start empty: %v", err)
		raw, err := json.Marshal(v06RightsDisk{v06RightsSchema, c.store.anchor, map[string]originalenvelope.InstalledRights{}})
		if err != nil {
			return err
		}
		if err := writePrivateAuthorityState(files.dir, raw); err != nil {
			return err
		}
	} else if files.guardReady() == nil {
		return nil
	}
	if err := os.Remove(filepath.Join(files.dir, guardName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := files.setGuard(cleanGuard, true); err != nil {
		return err
	}
	return syncDirectory(files.dir)
}

// load reads the memory under the exclusive lock.
func (c *ConnectionRights) load() (v06RightsDisk, error) {
	if state, err := c.store.readLocked(); err == nil {
		return state, nil
	}
	if err := c.repair(); err != nil {
		return v06RightsDisk{}, err
	}
	return c.store.readLocked()
}

// Admit first stores a newer carried decision, so that a revocation survives
// the refusal of the command that brought it. It then evaluates the newest
// known decision and runs claim before any later update can be stored. The
// claim may take only the operation journal lock and must not start an effect.
func (c *ConnectionRights) Admit(subject originalenvelope.PublicKey, carried *originalenvelope.SignedRights, now time.Time,
	permits func(originalenvelope.SignedRights) error, claim func() error) error {
	if c == nil || subject == (originalenvelope.PublicKey{}) || permits == nil || claim == nil ||
		carried != nil && carried.Record.Subject != subject {
		return ErrDenied
	}
	if carried != nil {
		if err := c.Store([]originalenvelope.SignedRights{*carried}, now); err != nil {
			return err
		}
	}
	return c.read(func(state v06RightsDisk) error {
		installed, known := state.Rights[subjectIndex(subject)]
		if !known {
			return ErrNotGranted
		}
		if installed.Conflict {
			return ErrConflict
		}
		if err := permits(installed.SignedRights); err != nil {
			return err
		}
		return claim()
	})
}

// Store installs decisions without admitting work. A stale record is not an
// error, and one bad record does not hold back a revocation beside it.
func (c *ConnectionRights) Store(records []originalenvelope.SignedRights, now time.Time) error {
	return c.install(records, now, maxSubjects)
}

// Announce installs revocations that no command of theirs has brought. One for
// a connection known here is always kept. Others are dropped without an error
// once they would take the room of working connections: such a connection still
// brings its own newest decision with its first command.
func (c *ConnectionRights) Announce(records []originalenvelope.SignedRights, now time.Time) error {
	return c.install(records, now, maxAnnouncedSubjects)
}

func (c *ConnectionRights) install(records []originalenvelope.SignedRights, now time.Time, room int) error {
	if c == nil {
		return ErrDenied
	}
	noRoom := func(state v06RightsDisk, record originalenvelope.SignedRights) bool {
		_, known := state.Rights[subjectIndex(record.Record.Subject)]
		return !known && room < maxSubjects && len(state.Rights) >= room
	}
	fresh := records[:0:0]
	if err := c.read(func(state v06RightsDisk) error {
		for _, record := range records {
			if !noRoom(state, record) && !installedSame(state.Rights[subjectIndex(record.Record.Subject)], record) {
				fresh = append(fresh, record)
			}
		}
		return nil
	}); err != nil || len(fresh) == 0 {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.locked((*flock.Flock).TryLockContext, func() error {
		state, err := c.load()
		if err != nil {
			return err
		}
		var failed error
		for _, record := range fresh {
			if noRoom(state, record) {
				continue
			}
			if err := c.merge(state, record, now); err != nil && !errors.Is(err, ErrStale) {
				failed = errors.Join(failed, err)
			}
		}
		if err := c.remember(state); err != nil {
			return errors.Join(failed, err)
		}
		return failed
	})
}

func installedSame(installed originalenvelope.InstalledRights, carried originalenvelope.SignedRights) bool {
	return !installed.Conflict && installed.CurrentVersion != 0 && installed.CurrentVersion == carried.Record.Version &&
		bytes.Equal(installed.Signature, carried.Signature)
}

// merge persists each accepted record before it returns.
func (c *ConnectionRights) merge(state v06RightsDisk, carried originalenvelope.SignedRights, now time.Time) error {
	carried = cloneV06Rights(carried)
	canonical, err := originalenvelope.AuthenticateRights(c.store.anchor, carried)
	if err != nil || carried.Record.NotAfter == nil {
		return ErrDenied
	}
	key := subjectIndex(carried.Record.Subject)
	next, changed, decision := decideV06Rights(state.Rights[key], carried, canonical)
	if !changed {
		return decision
	}
	// Every earlier decision for a subject ends no later than its successor,
	// so an expired record can be forgotten without reviving an older one.
	for other, record := range state.Rights {
		if until := record.Record.NotAfter; other != key && until != nil && now.After(until.Add(connectionRightsSkew)) {
			delete(state.Rights, other)
		}
	}
	if _, exists := state.Rights[key]; !exists && len(state.Rights) >= maxSubjects && !c.forgetIdleGrant(state) {
		return errConnectionCapacity
	}
	prior, existed := state.Rights[key]
	state.Rights[key] = next
	raw, err := json.Marshal(state)
	if err != nil || len(raw) > maxStateBytes {
		if delete(state.Rights, key); existed {
			state.Rights[key] = prior
		}
		return ErrDenied
	}
	files := c.store.files
	if err := files.setGuard(dirtyGuard, false); err != nil {
		return err
	}
	if err := writePrivateAuthorityState(files.dir, raw); err != nil {
		return err
	}
	if err := files.setGuard(cleanGuard, false); err != nil {
		return err
	}
	return decision
}

// forgetIdleGrant drops the grant that ends first. Its connection brings a
// decision with its next command. A decision that refuses this machine is never
// dropped this way, or an older grant could come back.
func (c *ConnectionRights) forgetIdleGrant(state v06RightsDisk) bool {
	idle := ""
	for key, record := range state.Rights {
		if !record.Conflict && record.Record.NotAfter != nil && c.allows(record.SignedRights) &&
			(idle == "" || record.Record.NotAfter.Before(*state.Rights[idle].Record.NotAfter)) {
			idle = key
		}
	}
	delete(state.Rights, idle)
	return idle != ""
}

// NewerThan returns the decision known for subject if it is newer than version.
// An unreadable memory knows none: the caller asks its own store as well.
func (c *ConnectionRights) NewerThan(subject originalenvelope.PublicKey, version uint64) (newer originalenvelope.SignedRights, known bool) {
	_ = c.read(func(state v06RightsDisk) error {
		installed, exists := state.Rights[subjectIndex(subject)]
		if exists && installed.CurrentVersion > version {
			newer, known = cloneV06Rights(installed.SignedRights), true
		}
		return nil
	})
	return newer, known
}

func (c *ConnectionRights) statePath() string { return filepath.Join(c.store.files.dir, stateName) }

func (c *ConnectionRights) remember(state v06RightsDisk) error {
	info, err := os.Lstat(c.statePath())
	if err != nil {
		return err
	}
	c.state, c.loaded = state, info
	return nil
}

// current reports whether the verified copy in memory is still the file. A
// second executor process replaces the file, it never rewrites it in place.
func (c *ConnectionRights) current() bool {
	info, err := os.Lstat(c.statePath())
	return err == nil && c.loaded != nil && os.SameFile(info, c.loaded) &&
		info.Size() == c.loaded.Size() && info.ModTime().Equal(c.loaded.ModTime())
}

func (c *ConnectionRights) read(use func(v06RightsDisk) error) error {
	for {
		c.mu.RLock()
		used := false
		err := c.locked((*flock.Flock).TryRLockContext, func() error {
			if c.store.files.guardReady() != nil || !c.current() {
				return nil
			}
			used = true
			return use(c.state)
		})
		c.mu.RUnlock()
		if err != nil || used {
			return err
		}
		c.mu.Lock()
		err = c.locked((*flock.Flock).TryLockContext, func() error {
			state, err := c.load()
			if err != nil {
				return err
			}
			return c.remember(state)
		})
		c.mu.Unlock()
		if err != nil {
			return err
		}
	}
}

func (c *ConnectionRights) locked(take func(*flock.Flock, context.Context, time.Duration) (bool, error), run func() error) error {
	lock := flock.New(filepath.Join(c.store.files.dir, ".lock"), flock.SetPermissions(0600))
	defer lock.Close()
	ctx, cancel := context.WithTimeout(context.Background(), connectionRightsLockWait)
	defer cancel()
	if held, err := take(lock, ctx, 5*time.Millisecond); err != nil || !held {
		return errors.New("signed rights are locked by another process")
	}
	return run()
}
