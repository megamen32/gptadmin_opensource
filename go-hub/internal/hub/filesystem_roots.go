package hub

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	filesystemRootsStateFilename = "filesystem_roots_state.json"
	filesystemRootsMaxPerMachine = 64
	filesystemRootsMaxPathLen    = 4096
)

// Machine approved working directories extend the executor's configured
// inspection roots for file_share/file_transfer/fleet_transfer streams. They
// never widen scoped profiles and the executor still re-validates every path
// against its real directories, refusing symlinks.
func normalizeFilesystemRootGrant(machine string, roots []string) ([]string, error) {
	if machine == "" || machine != canonicalShellQueueName(machine) || strings.ContainsAny(machine, "/\\") {
		return nil, errors.New("machine must be a canonical executor name")
	}
	if len(roots) > filesystemRootsMaxPerMachine {
		return nil, errors.New("too many approved directories")
	}
	out := make([]string, 0, len(roots))
	seen := map[string]bool{}
	for _, root := range roots {
		if len(root) > filesystemRootsMaxPathLen {
			return nil, errors.New("approved directory is too long")
		}
		clean := filepath.Clean(root)
		if !filepath.IsAbs(clean) || clean != root || clean == string(filepath.Separator) {
			return nil, fmt.Errorf("approved directory %q must be a clean absolute path", root)
		}
		if seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	sort.Strings(out)
	return out, nil
}

// ownerFileRoots is the pure decision behind the shell/file parity: a caller
// already authorized for unrestricted shell on the target gains the machine's
// approved directories for file streams. Everything else stays scoped.
func ownerFileRoots(grants map[string][]string, machine string, callerShellAuthorized bool) ([]string, bool) {
	if !callerShellAuthorized || machine == "" {
		return nil, false
	}
	roots := grants[machine]
	return roots, len(roots) != 0
}

func (s *Server) filesystemRootsStatePath() string {
	if s.cfg.ConfigDir == "" {
		return ""
	}
	return filepath.Join(s.authStoreDir(), filesystemRootsStateFilename)
}

// loadFilesystemRootsState merges the disk state with the ordered fsroots
// records, the same overlay the profile domain uses, so a writer-side admin
// grant reaches every reader.
func (s *Server) loadFilesystemRootsState() error {
	grants := map[string][]string{}
	if path := s.filesystemRootsStatePath(); path != "" {
		if err := readAccessStateJSON(path, 4<<20, &grants); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if s.ordered != nil {
		if err := overlayOrdered(s.ordered, "fsroots", grants); err != nil {
			return err
		}
	}
	for machine, roots := range grants {
		normalized, err := normalizeFilesystemRootGrant(machine, roots)
		if err != nil {
			return fmt.Errorf("filesystem roots for %s: %w", machine, err)
		}
		grants[machine] = normalized
	}
	s.mu.Lock()
	s.fsRootGrants = grants
	s.mu.Unlock()
	return nil
}

func (s *Server) saveFilesystemRootsStateLocked(grants map[string][]string) error {
	if s.ordered != nil {
		before := map[string][]string{}
		for machine, roots := range s.fsRootGrants {
			before[machine] = roots
		}
		if err := writeOrderedChanges(s.ordered, "fsroots", before, grants); err != nil {
			return err
		}
	}
	path := s.filesystemRootsStatePath()
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	if err := writeAccessStateJSON(path, grants, 4<<20); err != nil {
		return err
	}
	s.fsRootGrants = grants
	return nil
}

// machineFileRoots returns the approved directories for one machine.
func (s *Server) machineFileRoots(machine string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.fsRootGrants[machine]...)
}

// machineFileRootsMap snapshots every machine's approved directories.
func (s *Server) machineFileRootsMap() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	grants := make(map[string][]string, len(s.fsRootGrants))
	for machine, roots := range s.fsRootGrants {
		grants[machine] = roots
	}
	return grants
}

// ownerFileRootsForRequest mirrors the shell's stance for file streams: a
// caller that may run unrestricted shell on the target receives the machine's
// approved directories as the stream roots.
func (s *Server) ownerFileRootsForRequest(r *http.Request, target string) ([]string, bool) {
	machine, ok := filesystemACLTargetServer(target)
	if !ok {
		return nil, false
	}
	// The same caller class the shell trusts: whatever this hub already
	// authorizes for unrestricted shell_exec on the target.
	authorized := authorizeToolCall(r, target, "shell_exec") == nil
	return ownerFileRoots(s.machineFileRootsMap(), machine, authorized)
}

func (s *Server) adminFilesystemRoots(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "GET required"})
		return
	}
	s.mu.Lock()
	machines := make(map[string][]string, len(s.fsRootGrants))
	for machine, roots := range s.fsRootGrants {
		machines[machine] = append([]string(nil), roots...)
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"machines": machines})
}

func (s *Server) adminFilesystemRootMachine(w http.ResponseWriter, r *http.Request) {
	machine := strings.TrimPrefix(r.URL.Path, "/admin/api/filesystem-roots/")
	if s.ordered != nil {
		if err := s.ordered.writable(); err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": err.Error()})
			return
		}
	}
	var req struct {
		Roots []string `json:"roots"`
	}
	switch r.Method {
	case http.MethodPut:
		if err := readJSON(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
			return
		}
		roots, err := normalizeFilesystemRootGrant(machine, req.Roots)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
			return
		}
		s.mu.Lock()
		grants := map[string][]string{}
		for m, existing := range s.fsRootGrants {
			grants[m] = existing
		}
		grants[machine] = roots
		if err := s.saveFilesystemRootsStateLocked(grants); err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
			return
		}
		s.mu.Unlock()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"machine": machine, "roots": roots})
	case http.MethodDelete:
		s.mu.Lock()
		grants := map[string][]string{}
		for m, roots := range s.fsRootGrants {
			if m != machine {
				grants[m] = roots
			}
		}
		err := s.saveFilesystemRootsStateLocked(grants)
		s.mu.Unlock()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"machine": machine, "roots": []string{}})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "PUT or DELETE required"})
	}
}
