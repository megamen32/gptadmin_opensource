package hub

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/gofrs/flock"
)

// A runtime has a unique, never-reused name and holds an OS lock for its
// lifetime. No clock/heartbeat timeout may declare a paused live owner dead.
// This is local shared-disk ownership, not distributed consensus.
type taskOwner struct {
	id   string
	lock *flock.Flock
	// writer ends with the lock, also in a runtime that is dropped unclosed.
	writer *taskWriter
}

func (s *Server) ensureTaskOwnerLocked() (string, error) {
	if s.taskRuntimeClosed {
		return "", fmt.Errorf("task runtime is closed")
	}
	if s.cfg.ConfigDir == "" {
		return "", nil
	}
	if s.taskOwner != nil {
		return s.taskOwner.id, nil
	}
	dir := filepath.Join(s.cfg.ConfigDir, "task-owners")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	owner := &taskOwner{id: newID(), writer: newTaskWriter()}
	owner.lock = flock.New(filepath.Join(dir, owner.id+".lock"))
	held, err := owner.lock.TryLock()
	if err != nil {
		return "", err
	}
	if !held {
		return "", fmt.Errorf("task owner identity collision")
	}
	runtime.SetFinalizer(owner, func(o *taskOwner) {
		_ = o.writer.close()
		_ = o.lock.Close()
	})
	s.taskOwner = owner
	s.taskWriter.Store(owner.writer)
	return owner.id, nil
}

func (s *Server) taskOwnerAlive(owner string) (bool, error) {
	if owner == "" || s.cfg.ConfigDir == "" {
		return false, nil
	}
	if strings.ContainsAny(owner, "/\\.") || len(owner) > 128 {
		return false, fmt.Errorf("invalid task owner identifier")
	}
	if s.taskOwner != nil && s.taskOwner.id == owner {
		return !s.taskRuntimeClosed, nil
	}
	probe := flock.New(filepath.Join(s.cfg.ConfigDir, "task-owners", owner+".lock"))
	if _, err := os.Stat(probe.Path()); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	held, err := probe.TryLock()
	if err != nil {
		return false, err
	}
	defer probe.Close()
	return !held, nil
}

// Close releases task ownership after HTTP serving and in-flight operations
// have stopped. It is idempotent; a closed runtime cannot create new tasks.
func (s *Server) Close() error {
	s.exposeTunnels.close()
	s.stopMembershipLoops()
	if v, ok := childSearchCaches.Load(s); ok {
		v.(*childSearchSchemaCache).close()
	}
	childSearchCaches.Delete(s)
	if v, ok := registeredRootSearchCaches.Load(s); ok {
		v.(*registeredRootSchemaCache).close()
	}
	registeredRootSearchCaches.Delete(s)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskRuntimeClosed {
		return nil
	}
	s.admissionState.Store(nil)
	s.taskRuntimeClosed = true
	s.cancelParkedPollsLocked()
	var closeErr error
	if s.quorumNode != nil {
		if err := s.quorumNode.Close(); err != nil {
			closeErr = err
		}
		s.quorumNode = nil
	}
	if s.authRuntimeLock != nil {
		_ = s.authRuntimeLock.Close()
	}
	if s.nodePeerClient != nil {
		s.nodePeerClient.CloseIdleConnections()
	}
	for _, client := range s.nodePeerPinnedClients {
		client.CloseIdleConnections()
	}
	if s.taskRuntimeStop != nil {
		close(s.taskRuntimeStop)
	}
	if s.taskOwner != nil {
		runtime.SetFinalizer(s.taskOwner, nil)
		s.taskWriter.Store(nil)
		if err := s.taskOwner.writer.close(); err != nil && closeErr == nil {
			closeErr = err
		}
		if err := s.taskOwner.lock.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	s.toolSearchMu.Lock()
	s.toolSearchClosed = true
	var searchMemoryReleases []func()
	for _, entry := range s.toolSearches {
		entry.index.mu.Lock()
		if err := entry.index.db.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
		entry.index.mu.Unlock()
		searchMemoryReleases = append(searchMemoryReleases, entry.release)
	}
	s.toolSearches = nil
	s.toolSearchMu.Unlock()
	for _, release := range searchMemoryReleases {
		release()
	}
	s.contentMu.Lock()
	if s.contentStore != nil {
		if err := s.contentStore.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
		s.contentStore = nil
	}
	s.contentMu.Unlock()
	return closeErr
}
