//go:build linux || darwin

package server

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkerStorageDisposal(t *testing.T) {
	const window = 15 * time.Minute
	for name, c := range map[string]struct {
		state workerJournalState
		age   time.Duration
		want  bool
	}{
		"running":               {workerJournalLive, 30 * 24 * time.Hour, false},
		"finished":              {workerJournalCompleted, 0, true},
		"unknown is kept":       {workerJournalUnknown, 24 * time.Hour, false},
		"unknown after a week":  {workerJournalUnknown, 8 * 24 * time.Hour, true},
		"no slot, maybe queued": {workerJournalAbsent, time.Hour, false},
		"no slot, old":          {workerJournalAbsent, 25 * time.Hour, true},
	} {
		if got := workerStorageDisposable(c.state, c.age, window); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestSweepKeepsAWorkerThatStillHoldsItsLock(t *testing.T) {
	identity := t.TempDir()
	s := New(Config{IdentityDir: identity, OutboxDir: filepath.Join(t.TempDir(), "outbox")})
	defer s.Close()
	base := filepath.Join(identity, "shellmcp-workers")
	op := fmt.Sprintf("%x", sha256.Sum256([]byte("sweep")))
	root, err := s.openWorkerOperationStorage(op, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	lease, err := tryLockDetachedWorker(root)
	if err != nil {
		t.Fatal(err)
	}
	interrupted := filepath.Join(base, retiredWorkerPrefix+"0011")
	if err := os.Mkdir(interrupted, 0o700); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(48 * time.Hour)
	s.sweepWorkerStorage(later)
	if _, err := os.Stat(filepath.Join(base, op)); err != nil {
		t.Fatal("removed the storage of a live worker")
	}
	if _, err := os.Stat(interrupted); !os.IsNotExist(err) {
		t.Fatal("an interrupted removal was not finished")
	}
	lease.Close()
	s.sweepWorkerStorage(later)
	if _, err := os.Stat(filepath.Join(base, op)); !os.IsNotExist(err) {
		t.Fatal("old storage without a slot stays forever")
	}
}
