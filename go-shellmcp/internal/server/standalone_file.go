package server

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/fsacl"
)

type orderedReplacement struct {
	Action   string `json:"action,omitempty"`
	ID       string `json:"authority_request_id"`
	Epoch    uint64 `json:"authority_epoch"`
	Path     string `json:"path"`
	Expected string `json:"expected_sha256"`
	Data     []byte `json:"data_base64"`
}

func (s *Server) standaloneReplace(a *standaloneAuthority, w http.ResponseWriter, r *http.Request, body []byte) {
	var req orderedReplacement
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	now := time.Now()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || (req.Epoch == 0 && !a.rosterMode) || !authorityRequestID(req.ID, now) || req.Data == nil || len(req.Expected) != 64 || strings.ToLower(req.Expected) != req.Expected {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid ordered replacement"})
		return
	}
	if _, err := hex.DecodeString(req.Expected); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid expected digest"})
		return
	}
	if req.Action == "check" {
		s.checkStandaloneReplacement(a, w, r, req)
		return
	}
	if req.Action != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid ordered replacement action"})
		return
	}
	attempt, ok := s.reserveStandalone(a, w, req.ID, req.Epoch, authority.OrderedFileReplaceRight)
	if !ok {
		return
	}
	err := s.replaceUnderFence(a, r, req, attempt)
	if err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, authority.ErrDenied) {
			status = http.StatusForbidden
		}
		if errors.Is(err, errTransferChanged) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]any{"error": "ordered replacement refused or unconfirmed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"authority_request_id": req.ID, "sha256": transferDigest(req.Data), "effect_outcome": "completed"})
}

func (s *Server) replaceUnderFence(a *standaloneAuthority, r *http.Request, req orderedReplacement, attempt authority.Attempt) error {
	// The dedicated root narrows the executor's existing file permissions.
	roots := []string{a.cfg.OrderedFileRoot}
	identity, err := filepath.EvalSymlinks(s.cfg.IdentityDir)
	if err != nil || filepath.Dir(roots[0]) == roots[0] || insideStorageRoots(identity, roots) || insideStorageRoots(roots[0], []string{identity}) {
		return authority.ErrDenied
	}
	policy := &fsacl.Policy{WriteRoots: &roots, RequireCanonicalRoots: true}
	root, rel, err := transferOpen(policy, req.Path, true)
	if err != nil {
		return authority.ErrDenied
	}
	defer root.Close()
	parent, err := root.OpenRoot(filepath.Dir(rel))
	if err != nil {
		return authority.ErrDenied
	}
	defer parent.Close()
	info, err := parent.Stat(".")
	if err != nil {
		return err
	}
	scope, _ := s.transferScope(r.Context())
	authorize := func(actual authority.Attempt) error {
		if actual != attempt {
			return authority.ErrDenied
		}
		allowed, name, e := transferOpen(scope, req.Path, true)
		if e != nil {
			return authority.ErrDenied
		}
		defer allowed.Close()
		current, e := allowed.Stat(filepath.Dir(name))
		if e != nil || !os.SameFile(info, current) {
			return authority.ErrDenied
		}
		return nil
	}
	if err := authorize(attempt); err != nil {
		return err
	}
	t := &binaryTransfer{parent: parent, parentInfo: info, name: filepath.Base(rel), replace: true, expected: req.Expected}
	return publishTransfer(t, root, rel, bytes.NewReader(req.Data), func(rename func() error) error {
		if err := s.refreshStandalone(a); err != nil {
			return err
		}
		return a.admission.CommitOrderedFile(attempt.Coordinator, attempt, authorize, func(authority.Attempt) error {
			if err := rename(); err != nil {
				return err
			}
			if err := syncCommitParent(parent); err != nil {
				return err
			}
			return s.saveOrderedCommit(attempt, req, time.Now())
		})
	})
}
