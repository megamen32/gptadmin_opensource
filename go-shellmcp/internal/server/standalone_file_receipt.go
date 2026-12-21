package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/fsacl"
)

func syncCommitParent(parent *os.Root) error {
	if runtime.GOOS == "windows" {
		return nil // Directory handles do not support FlushFileBuffers.
	}
	dir, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// Share the dispatch shard and lifetime, but keep result evidence separate:
// neither a dispatch claim nor a probabilistic ACK proves a rename.
type orderedCommit struct {
	Binding string
	Expiry  int64
}

func orderedBinding(attempt authority.Attempt, req orderedReplacement) string {
	data, _ := json.Marshal([]any{"ordered-file/v1", attempt, req.ID, req.Path, req.Expected, transferDigest(req.Data)})
	return transferDigest(data)
}

func (s *Server) orderedCommits(id string) (string, map[string]orderedCommit, error) {
	key := transferDigest([]byte(id))
	path := filepath.Join(s.cfg.IdentityDir, "owner-policy-fence", "file-"+key[:2]+".json")
	entries := make(map[string]orderedCommit)
	if err := readOperationJSON(path, dispatchBucketSlots*256, &entries); err != nil && !os.IsNotExist(err) {
		return "", nil, err
	}
	if entries == nil || len(entries) > dispatchBucketSlots {
		return "", nil, authority.ErrDenied
	}
	return path, entries, nil
}

// Called only after rename and directory sync, under the authority lock.
func (s *Server) saveOrderedCommit(attempt authority.Attempt, req orderedReplacement, now time.Time) error {
	path, entries, err := s.orderedCommits(req.ID)
	if err != nil {
		return err
	}
	for key, entry := range entries {
		if entry.Expiry <= now.Unix() {
			delete(entries, key)
		}
	}
	expiry, err := dispatchExpiry(req.ID)
	if err != nil || expiry <= now.Unix() || len(entries) >= dispatchBucketSlots {
		return authority.ErrDenied
	}
	entries[transferDigest([]byte(req.ID))] = orderedCommit{orderedBinding(attempt, req), expiry}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	return writeOutboxFile(path, data)
}

func (s *Server) checkStandaloneReplacement(a *standaloneAuthority, w http.ResponseWriter, r *http.Request, req orderedReplacement) {
	result := map[string]any{"authority_request_id": req.ID, "effect_outcome": "unknown"}
	defer writeJSON(w, http.StatusOK, result)
	var bundle standaloneAssertions
	if readStandaloneAuthorityFile(s.cfg.IdentityDir, a.cfg.SignedStateFile, &bundle) != nil {
		return
	}
	attempt := authority.Attempt{Owner: a.cfg.Owner, Executor: a.cfg.Executor, Subject: a.cfg.Subject,
		Coordinator: a.coordinator, Epoch: req.Epoch, Right: authority.OrderedFileReplaceRight}
	roots := []string{a.cfg.OrderedFileRoot}
	scope, _ := s.transferScope(r.Context())
	binding := orderedBinding(attempt, req)
	read := func() error {
		for _, policy := range []*fsacl.Policy{scope, {WriteRoots: &roots, RequireCanonicalRoots: true}} {
			root, _, err := transferOpen(policy, req.Path, true)
			if err != nil {
				return err
			}
			root.Close()
		}
		_, entries, err := s.orderedCommits(req.ID)
		entry := entries[transferDigest([]byte(req.ID))]
		expiry, _ := dispatchExpiry(req.ID)
		if err != nil || entry.Binding != binding || entry.Expiry != expiry || expiry <= time.Now().Unix() {
			return authority.ErrDenied
		}
		return nil
	}
	if a.rosterMode != (bundle.Roster != nil) {
		return
	}
	var err error
	if a.rosterMode {
		err = a.admission.CheckRosterFile(attempt, a.proof, bundle.Policy, *bundle.Roster, read)
	} else {
		err = a.admission.CheckOrderedFile(a.coordinator, attempt, bundle.Policy, bundle.Fence, read)
	}
	if err == nil {
		result["effect_outcome"] = "completed"
		result["sha256"] = transferDigest(req.Data)
	}
}
