//go:build linux || darwin

package server

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

// workerUnknownRetention keeps the evidence of an unknown outcome for a person
// to inspect. The journal's own filter refuses that operation forever.
const workerUnknownRetention = 7 * 24 * time.Hour

const retiredWorkerPrefix = ".retired-"

type workerJournalState uint8

const (
	workerJournalAbsent    workerJournalState = iota // no slot, no unknown mark
	workerJournalLive                                // claimed, outcome not recorded
	workerJournalCompleted                           // the slot itself holds the receipt
	workerJournalUnknown                             // refused forever by the filter
)

// workerStorageDisposable decides from the journal alone. The directory exists to
// stop a second start while the outcome is open. Once the slot has a terminal
// receipt, or the filter refuses the key, the slot does that job.
func workerStorageDisposable(state workerJournalState, age, replayWindow time.Duration) bool {
	switch state {
	case workerJournalCompleted:
		return true
	case workerJournalUnknown:
		return age > workerUnknownRetention
	case workerJournalAbsent:
		// The slot went after delivery and the replay window; an older version
		// left the directory. Wait well past any offer that is still under way.
		return age > max(replayWindow, 24*time.Hour)
	}
	return false
}

func workerOperationNames(items []fs.DirEntry) []string {
	names := make([]string, 0, len(items))
	for _, item := range items {
		if !strings.HasPrefix(item.Name(), ".") {
			names = append(names, item.Name())
		}
	}
	return names
}

func (s *Server) workerJournalState(op string) (workerJournalState, error) {
	location, _, valid := operationAddress(op)
	if !valid {
		return workerJournalLive, errInvalidDispatch
	}
	state := workerJournalAbsent
	err := s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		for _, r := range b.Slots {
			if r.Key != op {
				continue
			}
			state = workerJournalLive
			if r.Expires != 0 {
				state = workerJournalCompleted
			}
			break
		}
		if state != workerJournalLive && b.Unknown.match(sha256.Sum256([]byte(op)), false) {
			state = workerJournalUnknown
		}
		return false, nil
	})
	return state, err
}

// releaseWorkerStorage removes one operation directory if the journal no longer
// needs it and its worker process is gone. It reports whether nothing is left.
func (s *Server) releaseWorkerStorage(base, op string, now time.Time) bool {
	state, err := s.workerJournalState(op)
	if err != nil {
		return false
	}
	path := filepath.Join(base, op)
	info, err := os.Lstat(path)
	if err != nil {
		return os.IsNotExist(err)
	}
	if !info.IsDir() || !workerStorageDisposable(state, now.Sub(info.ModTime()), s.cfg.ReplayWindow) {
		return false
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return false
	}
	defer root.Close()
	lease, err := tryLockDetachedWorker(root)
	if err != nil {
		return false // The worker has published its result but still runs.
	}
	defer lease.Close()
	guard := flock.New(filepath.Join(base, workerCapacityLock), flock.SetPermissions(0600))
	if err := guard.Lock(); err != nil {
		return false
	}
	defer guard.Unlock()
	var token [8]byte
	if _, err := rand.Read(token[:]); err != nil {
		return false
	}
	// The rename makes the removal one step for every reader.
	retired := filepath.Join(base, fmt.Sprintf("%s%x", retiredWorkerPrefix, token))
	if err := os.Rename(path, retired); err != nil {
		return false
	}
	_ = os.RemoveAll(retired)
	return true
}

func (s *Server) workerStorageBases() []string {
	if s.cfg.IdentityDir == "" {
		return nil
	}
	return []string{filepath.Join(s.cfg.IdentityDir, "shellmcp-workers"), filepath.Join(s.cfg.IdentityDir, "shellmcp-sequence-workers")}
}

// sweepWorkerStorage also finishes a removal that a crash interrupted.
func (s *Server) sweepWorkerStorage(now time.Time) {
	for _, base := range s.workerStorageBases() {
		items, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, item := range items {
			if strings.HasPrefix(item.Name(), retiredWorkerPrefix) {
				_ = os.RemoveAll(filepath.Join(base, item.Name()))
			}
		}
		for _, op := range workerOperationNames(items) {
			s.releaseWorkerStorage(base, op, now)
		}
	}
}

// releaseDetachedOperation runs right after a command finished. The worker exits
// a moment after it publishes the result; the periodic sweep covers a slow one.
func (s *Server) releaseDetachedOperation(op string) {
	location, _, valid := operationAddress(op)
	bases := s.workerStorageBases()
	if !valid || len(bases) == 0 || s.detachedWorkerExecutable == "" {
		return
	}
	base := bases[0]
	if location.sequenced {
		base = bases[1]
	}
	for attempt := 0; attempt < 20; attempt++ {
		if s.releaseWorkerStorage(base, op, time.Now()) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
