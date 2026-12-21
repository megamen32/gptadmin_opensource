package operation

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/gofrs/flock"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

type state string

const (
	ready     state = "ready"
	pending   state = "check"
	completed state = "completed"
)

type record struct {
	ID       [16]byte
	Sequence uint64
	Attempt  uint64
	State    state
}

func (r record) ref(identity Identity, key string) Ref {
	return Ref{identity, hex.EncodeToString(r.ID[:]), key, r.Sequence}
}

// Only the latest identity per command is needed. The sequence high-water
// mark and its new record must become durable in the same commit.
type journal struct {
	Identity Identity
	Last     uint64
	Entries  map[string]record
}

func journalPath(directory string, identity Identity) (string, error) {
	if directory == "" || identity.Domain == "" || identity.Executor == "" || !utf8.ValidString(identity.Domain) || !utf8.ValidString(identity.Executor) {
		return "", errors.New("missing private directory, domain or executor")
	}
	dir, err := filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("operation journal requires a private directory")
	}
	raw, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("native-v1-%x", sha256.Sum256(raw))), nil
}

func encodeJournal(j journal) ([]byte, error) {
	raw, err := json.Marshal(j)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	return append(raw, digest[:]...), nil
}

func decodeJournal(raw []byte, identity Identity) (journal, error) {
	invalid := errors.New("invalid operation journal; restore before sending")
	var j journal
	if len(raw) <= sha256.Size || json.Unmarshal(raw[:len(raw)-sha256.Size], &j) != nil || j.Identity != identity || j.Last == 0 {
		return journal{}, invalid
	}
	canonical, err := encodeJournal(j)
	if err != nil || !bytes.Equal(raw, canonical) {
		return journal{}, invalid
	}
	var highest uint64
	for key, r := range j.Entries {
		if !operationwire.Digest(key) || r.Sequence == 0 || r.ID == ([16]byte{}) || (r.State != ready && r.State != pending && r.State != completed) {
			return journal{}, invalid
		}
		highest = max(highest, r.Sequence)
	}
	if highest != j.Last {
		return journal{}, invalid
	}
	return j, nil
}

func (c *Client) update(change func(*journal) (bool, error)) error {
	lock := flock.New(c.path + ".lock")
	if err := lock.Lock(); err != nil {
		return err
	}
	defer lock.Unlock()
	j := journal{Identity: c.identity, Entries: make(map[string]record)}
	raw, err := os.ReadFile(c.path)
	if err == nil {
		j, err = decodeJournal(raw, c.identity)
		if err != nil {
			return err
		}
	} else {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := os.Lstat(c.path + ".initialized"); err == nil {
			return errors.New("missing operation journal; restore before sending")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	changed, err := change(&j)
	if err != nil || !changed {
		return err
	}
	raw, err = encodeJournal(j)
	if err != nil {
		return err
	}
	return replaceJournal(c.path, raw)
}

func replaceJournal(path string, raw []byte) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := os.CreateTemp(dir.Name(), ".native-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	// Keep a sentinel so a lost journal cannot silently restart the counter.
	marker, err := os.OpenFile(path+".initialized", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		if err := marker.Close(); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	return dir.Sync()
}

func nextRecord(r record, from, to state, attempt uint64) (record, error) {
	if r.State == completed {
		return r, ErrCompleted
	}
	if r.State != from {
		return r, ErrCheckRequired
	}
	if from == to {
		return r, nil
	}
	if from == ready {
		if r.Attempt == ^uint64(0) {
			return r, errors.New("operation attempts exhausted")
		}
		r.Attempt++
	} else if r.Attempt != attempt {
		return r, ErrStale
	}
	r.State = to
	return r, nil
}

func (c *Client) transition(ref Ref, from, to state, attempt uint64) (uint64, error) {
	var observed uint64
	err := c.update(func(j *journal) (bool, error) {
		r, ok := j.Entries[ref.CommandHash]
		if !ok || r.ref(j.Identity, ref.CommandHash) != ref {
			return false, ErrStale
		}
		next, err := nextRecord(r, from, to, attempt)
		observed = r.Attempt
		j.Entries[ref.CommandHash] = next
		return next != r, err
	})
	return observed, err
}
