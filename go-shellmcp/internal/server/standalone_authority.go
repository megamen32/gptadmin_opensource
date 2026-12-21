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
}

type standaloneAssertions struct {
	Policy authority.SignedPolicy `json:"policy"`
	Fence  authority.SignedFence  `json:"fence"`
}

type standaloneExecRequest struct {
	shell.Request
	Epoch uint64 `json:"authority_epoch"`
	ID    string `json:"authority_request_id"`
}

// A standalone override is not an enrollment path: both files must already
// sit directly in the same service-private identity directory as the old key.
func readStandaloneAuthorityFile(dir, path string, dst any) error {
	if !filepath.IsAbs(dir) || !filepath.IsAbs(path) || filepath.Dir(path) != dir ||
		!filepath.IsLocal(filepath.Base(path)) {
		return errStandaloneAuthority
	}
	parent, err := os.Lstat(dir)
	if err != nil || !parent.IsDir() || parent.Mode().Perm() != 0700 {
		return errStandaloneAuthority
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 64<<10 {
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
	d := json.NewDecoder(io.LimitReader(f, (64<<10)+1))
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
	if err != nil || bundle.Policy.Record.Subject != cfg.Subject || a.ApplyPolicy(bundle.Policy) != nil || a.ApplyFence(bundle.Fence) != nil {
		return nil, errStandaloneAuthority
	}
	return &standaloneAuthority{cfg, a, security.B64(legacyBytes)}, nil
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
	if r.URL.Path == "/file/replace-ordered" {
		s.standaloneReplace(a, w, r, body)
		return
	}
	var request standaloneExecRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	now := time.Now()
	if dec.Decode(&request) != nil || dec.Decode(new(any)) != io.EOF || request.Background ||
		request.Epoch == 0 || !authorityRequestID(request.ID, now) || shell.ValidateCommandSpec(request.Request) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid standalone execution request"})
		return
	}
	if _, ok := s.reserveStandalone(a, w, request.ID, request.Epoch, now, "shell.exec"); !ok {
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
	if bundle.Policy.Record.Subject != a.cfg.Subject || a.admission.ApplyPolicy(bundle.Policy) != nil || a.admission.ApplyFence(bundle.Fence) != nil {
		return authority.ErrDenied
	}
	return nil
}

func (s *Server) reserveStandalone(a *standaloneAuthority, w http.ResponseWriter, id string, epoch uint64, now time.Time, right string) (authority.Attempt, bool) {
	attempt := authority.Attempt{Owner: a.cfg.Owner, Executor: a.cfg.Executor, Subject: a.cfg.Subject,
		Coordinator: a.cfg.LegacyCoordinator, Epoch: epoch, Right: right}
	err := s.refreshStandalone(a)
	if err == nil {
		err = a.admission.Admit(a.cfg.LegacyCoordinator, attempt, func(checked authority.Attempt) error {
			// The existing verifier already authenticated exactly these body bytes
			// including epoch and request ID; no token or request-provided identity maps a subject.
			if checked != attempt {
				return authority.ErrDenied
			}
			return nil
		}, func(reserved authority.Attempt) error {
			if reserved != attempt {
				return authority.ErrDenied
			}
			duplicate, err := s.updateDispatch(id, now, false)
			if duplicate || errors.Is(err, errStaleDispatch) {
				return errStandaloneDuplicate
			}
			return err
		})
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
