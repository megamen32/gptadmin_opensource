package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

var errStandaloneAuthority = errors.New("standalone signed authority unavailable")
var errStandaloneDuplicate = errors.New("standalone dispatch already reserved")

type standaloneAuthorityConfig struct {
	Owner             string   `json:"owner"`
	Executor          string   `json:"executor"`
	Subject           string   `json:"subject"`
	OwnerPublicKey    string   `json:"owner_public_key"`
	Coordinators      []string `json:"coordinators"`
	LegacyCoordinator string   `json:"legacy_coordinator"`
	SignedStateFile   string   `json:"signed_state_file"`
	OrderedFileRoot   string   `json:"ordered_file_root,omitempty"`
}

type standaloneAuthority struct {
	cfg             standaloneAuthorityConfig
	admission       *authority.Admission
	legacyPublicKey string
	rosterMode      bool
	coordinator     string
	proof           authority.CoordinatorProof
}

type standaloneAssertions struct {
	Policy authority.SignedPolicy  `json:"policy"`
	Fence  authority.SignedFence   `json:"fence"`
	Roster *authority.SignedRoster `json:"roster,omitempty"`
}

type standaloneExecRequest struct {
	shell.Request
	Epoch uint64 `json:"authority_epoch"`
	ID    string `json:"authority_request_id"`
}

// A standalone override is not an enrollment path: both files must already
// sit directly in the same service-private identity directory as the old key.
func readStandaloneAuthorityFile(dir, path string, dst any) error {
	return readPrivateAuthorityJSON(dir, path, dst, 64<<10)
}

func readPrivateAuthorityJSON(dir, path string, dst any, limit int64) error {
	if !filepath.IsAbs(dir) || !filepath.IsAbs(path) || filepath.Dir(path) != dir ||
		!filepath.IsLocal(filepath.Base(path)) {
		return errStandaloneAuthority
	}
	parent, err := os.Lstat(dir)
	if err != nil || !parent.IsDir() || parent.Mode().Perm() != 0700 {
		return errStandaloneAuthority
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > limit {
		return errStandaloneAuthority
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return errStandaloneAuthority
	}
	defer root.Close()
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return errStandaloneAuthority
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, limit+1))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil || d.Decode(new(any)) != io.EOF {
		return errStandaloneAuthority
	}
	return nil
}

func loadExistingStandaloneIdentity(dir string) (*security.Identity, error) {
	if !filepath.IsAbs(dir) {
		return nil, errStandaloneAuthority
	}
	parent, err := os.Lstat(dir)
	if err != nil || !parent.IsDir() || parent.Mode().Perm() != 0700 {
		return nil, errStandaloneAuthority
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errStandaloneAuthority
	}
	defer root.Close()
	readPublic := func(file string) ([]byte, error) {
		info, err := root.Lstat(file)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Size() > 8192 {
			return nil, errStandaloneAuthority
		}
		fd, err := root.Open(file)
		if err != nil {
			return nil, errStandaloneAuthority
		}
		defer fd.Close()
		return io.ReadAll(io.LimitReader(fd, 8193))
	}
	raw, err := readPublic("shellmcp_identity.json")
	if err != nil {
		return nil, errStandaloneAuthority
	}
	public, err := readPublic("shellmcp_ed25519.pub")
	if err != nil {
		return nil, errStandaloneAuthority
	}
	var id security.Identity
	if err := json.Unmarshal(raw, &id); err != nil || id.ServerID == "" || id.PublicKey != strings.TrimSpace(string(public)) ||
		id.Fingerprint != security.Fingerprint(id.PublicKey) {
		return nil, errStandaloneAuthority
	}
	key, err := security.B64Decode(id.PublicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errStandaloneAuthority
	}
	return &id, nil
}

func (s *Server) openStandaloneAuthority() (*standaloneAuthority, error) {
	host, _, addrErr := net.SplitHostPort(s.cfg.Addr)
	ip := net.ParseIP(host)
	if addrErr != nil || ip == nil || !ip.IsLoopback() || s.identity == nil ||
		s.cfg.QueueEnabled || s.cfg.HeartbeatEnabled || s.hub != nil || s.usesSSH() ||
		!filepath.IsAbs(s.cfg.IdentityDir) {
		return nil, errStandaloneAuthority
	}
	parent, err := os.Lstat(s.cfg.IdentityDir)
	if err != nil || !parent.IsDir() || parent.Mode().Perm() != 0700 {
		return nil, errStandaloneAuthority
	}
	var cfg standaloneAuthorityConfig
	if err := readStandaloneAuthorityFile(s.cfg.IdentityDir, s.cfg.LocalAuthorityConfig, &cfg); err != nil {
		return nil, err
	}
	if cfg.Executor != s.identity.ServerID || cfg.Subject == "" || cfg.LegacyCoordinator == "" ||
		cfg.SignedStateFile == s.cfg.LocalAuthorityConfig {
		return nil, errStandaloneAuthority
	}
	found := false
	for _, id := range cfg.Coordinators {
		if cfg.LegacyCoordinator == id {
			found = true
		}
	}
	if !found {
		return nil, errStandaloneAuthority
	}
	var bundle standaloneAssertions
	if err := readStandaloneAuthorityFile(s.cfg.IdentityDir, cfg.SignedStateFile, &bundle); err != nil {
		return nil, err
	}
	legacy := s.legacySigningKey()
	legacyBytes, legacyErr := security.B64Decode(legacy)
	ownerKey, ownerErr := security.B64Decode(cfg.OwnerPublicKey)
	if legacyErr != nil || ownerErr != nil || len(legacyBytes) != ed25519.PublicKeySize ||
		len(ownerKey) != ed25519.PublicKeySize || bytes.Equal(legacyBytes, ownerKey) {
		return nil, errStandaloneAuthority
	}
	a, err := authority.OpenSigned(s.cfg.IdentityDir, authority.ExplicitTrust{Owner: cfg.Owner, Executor: cfg.Executor,
		OwnerPublicKey: ed25519.PublicKey(ownerKey), Coordinators: cfg.Coordinators,
		CoordinatorBinding: cfg.LegacyCoordinator + ":" + security.B64(legacyBytes) + ";subject:" + cfg.Subject}, true)
	if err != nil {
		return nil, errStandaloneAuthority
	}
	adapter := &standaloneAuthority{cfg: cfg, admission: a, legacyPublicKey: security.B64(legacyBytes),
		rosterMode: bundle.Roster != nil, coordinator: cfg.LegacyCoordinator}
	if adapter.install(bundle) != nil {
		return nil, errStandaloneAuthority
	}
	return adapter, nil
}

func authorityRequestID(id string, now time.Time) bool {
	expiry, err := dispatchExpiry(id)
	return err == nil && expiry > now.Unix() && expiry <= now.Add(dispatchWindow+dispatchClockSkew).Unix() &&
		len(id) >= 3 && id[:3] == "t1_"
}

func (s *Server) standaloneExec(a *standaloneAuthority, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid standalone execution request"})
		return
	}
	if !s.authorizedSignatureWithKey(r, body, a.legacyPublicKey) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	if a.rosterMode {
		// The ID selects a key in the owner-signed roster, never a subject.
		request := *a
		request.coordinator = r.Header.Get("X-GPTAdmin-Coordinator")
		sig, err := security.B64Decode(r.Header.Get("X-GPTAdmin-Coordinator-Signature"))
		if err != nil || len(sig) != ed25519.SignatureSize || request.coordinator == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "coordinator signature required"})
			return
		}
		request.proof = authority.CoordinatorProof{Signature: sig, CanonicalRequest: security.Canonical(r.Method, r.URL.Path,
			r.Header.Get("X-GPTAdmin-Timestamp"), r.Header.Get("X-GPTAdmin-Nonce"), body)}
		a = &request
	}
	if r.URL.Path == "/file/replace-ordered" {
		s.standaloneReplace(a, w, r, body)
		return
	}
	var request standaloneExecRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	now := time.Now()
	if dec.Decode(&request) != nil || dec.Decode(new(any)) != io.EOF || request.Background ||
		(request.Epoch == 0 && !a.rosterMode) || !authorityRequestID(request.ID, now) || shell.ValidateCommandSpec(request.Request) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid standalone execution request"})
		return
	}
	if _, ok := s.reserveStandalone(a, w, request.ID, request.Epoch, "shell.exec"); !ok {
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	s.exec(w, r)
}

func (s *Server) refreshStandalone(a *standaloneAuthority) error {
	var bundle standaloneAssertions
	if err := readStandaloneAuthorityFile(s.cfg.IdentityDir, a.cfg.SignedStateFile, &bundle); err != nil {
		return err
	}
	return a.install(bundle)
}

func (a *standaloneAuthority) install(bundle standaloneAssertions) error {
	if a.rosterMode != (bundle.Roster != nil) || bundle.Policy.Record.Subject != a.cfg.Subject || a.admission.ApplyPolicy(bundle.Policy) != nil {
		return authority.ErrDenied
	}
	if !a.rosterMode {
		return a.admission.ApplyFence(bundle.Fence)
	}
	if bundle.Fence.Record != (authority.Fence{}) || len(bundle.Fence.Signature) != 0 {
		return authority.ErrDenied
	}
	for _, c := range bundle.Roster.Record.Coordinators {
		if security.B64(c.PublicKey) == a.legacyPublicKey {
			return authority.ErrDenied
		}
	}
	return a.admission.ApplyRoster(*bundle.Roster)
}

func (s *Server) reserveStandalone(a *standaloneAuthority, w http.ResponseWriter, id string, epoch uint64, right string) (authority.Attempt, bool) {
	attempt := authority.Attempt{Owner: a.cfg.Owner, Executor: a.cfg.Executor, Subject: a.cfg.Subject,
		Coordinator: a.coordinator, Epoch: epoch, Right: right}
	err := s.refreshStandalone(a)
	reserve := func(reserved authority.Attempt) error {
		duplicate, err := s.updateDispatch(id, time.Time{}, false)
		if duplicate || errors.Is(err, errStaleDispatch) {
			return errStandaloneDuplicate
		}
		if err == nil {
			attempt = reserved
		}
		return err
	}
	if err == nil {
		if a.rosterMode {
			var current uint64
			current, err = a.admission.AdmitOrdered(attempt, a.proof, func() error {
				return s.checkStandaloneSwitch(id)
			}, reserve)
			if errors.Is(err, authority.ErrStale) {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "stale coordinator", "authority_epoch": current})
				return authority.Attempt{}, false
			}
		} else {
			err = a.admission.Admit(a.coordinator, attempt, func(checked authority.Attempt) error {
				if checked != attempt {
					return authority.ErrDenied
				}
				return nil
			}, reserve)
		}
	}
	if err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, authority.ErrDenied) {
			status = http.StatusForbidden
		}
		if errors.Is(err, errStandaloneDuplicate) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]any{"error": "standalone authority refused execution"})
		return authority.Attempt{}, false
	}
	return attempt, true
}

func (s *Server) standaloneAuthorityHandler(a *standaloneAuthority) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "standalone authority unavailable"})
			return
		}
		switch r.URL.Path {
		case "/version":
			s.version(w, r)
		case "/file/replace-ordered":
			if a.cfg.OrderedFileRoot == "" {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "ordered replacement unavailable"})
				return
			}
			fallthrough
		case "/exec":
			s.standaloneExec(a, w, r)
		default:
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "route unavailable in standalone authority mode"})
		}
	})
}
