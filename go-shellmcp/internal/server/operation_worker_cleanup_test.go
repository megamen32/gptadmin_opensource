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
	const window, week = 15 * time.Minute, 7 * 24 * time.Hour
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
		if got := workerStorageDisposable(c.state, c.age, window, week); got != c.want {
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

func TestUnknownEvidenceRetentionIsConfigurable(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"": defaultUnknownRetention, "3600": time.Hour, " 7776000 ": 90 * 24 * time.Hour,
		"0": defaultUnknownRetention, "-5": defaultUnknownRetention, "week": defaultUnknownRetention, "9223372036854775807": defaultUnknownRetention,
	} {
		t.Setenv(unknownRetentionEnv, raw)
		s := New(Config{})
		if s.cfg.UnknownRetention != want {
			t.Errorf("%q: %s", raw, s.cfg.UnknownRetention)
		}
		s.Close()
	}
	t.Setenv(unknownRetentionEnv, "3600")
	s := New(Config{UnknownRetention: time.Minute, IdentityDir: t.TempDir(), OutboxDir: filepath.Join(t.TempDir(), "outbox")})
	defer s.Close()
	if s.cfg.UnknownRetention != time.Minute {
		t.Fatal("the environment overrode an explicit setting")
	}
}

func TestSweepFollowsTheConfiguredRetention(t *testing.T) {
	identity := t.TempDir()
	s := New(Config{IdentityDir: identity, OutboxDir: filepath.Join(t.TempDir(), "outbox"), UnknownRetention: time.Hour})
	defer s.Close()
	op := fmt.Sprintf("%x", sha256.Sum256([]byte("unknown")))
	root, err := s.openWorkerOperationStorage(op, true)
	if err != nil {
		t.Fatal(err)
	}
	root.Close()
	location, _, _ := operationAddress(op)
	if err := s.operationLocationShard(location, true, func(_ string, b *operationShard) (bool, error) {
		b.Unknown.match(sha256.Sum256([]byte(op)), true)
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		age  time.Duration
		kept bool
	}{{30 * time.Minute, true}, {2 * time.Hour, false}} {
		s.sweepWorkerStorage(time.Now().Add(c.age))
		if _, err := os.Stat(filepath.Join(identity, "shellmcp-workers", op)); (err == nil) != c.kept {
			t.Fatalf("after %s: %v", c.age, err)
		}
	}
	if state, err := s.workerJournalState(op); err != nil || state != workerJournalUnknown {
		t.Fatalf("the journal no longer refuses the command: %v %v", state, err)
	}
}
