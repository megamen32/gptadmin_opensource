package hub

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

const sequenceMarker = "sequence-admission-v1.json"

// This registration is outside the queue and its backups. Only the deployment
// authority writes it. Neither the queue nor the process environment names a
// verifier. The hash is of the canonical absolute configuration directory.
type SequenceRegistration struct {
	ConfigDir, Domain, RestoreEpoch, ManifestSHA256 string
	QueueDevice, QueueInode                         uint64
	AuthorityDigest, AuthorityWriter                string
	LocalRole, LocalPath, LocalMachine              string
	LocalTarget, LocalServerID, PhysicalIdentity    string
	Generation                                      uint64
	Verifier, LeaseKey                              ed25519.PublicKey
	Inventory                                       map[string][]SequenceOwnerPath
	MaxManifestBytes                                int64
}

// Issued only while the controller holds the owner/restore fence. The
// registration digest commits to the complete inventory and exact local role.
type SequenceOwnerLease struct {
	RegistrationSHA256, BootID string
	IssuedAt, ExpiresAt        int64
	Signature                  []byte
}

func (l SequenceOwnerLease) SigningBytes() []byte {
	raw, _ := json.Marshal([]any{"bezauthority/queue-lease/v1", l.RegistrationSHA256, l.BootID, l.IssuedAt, l.ExpiresAt})
	return raw
}

type sequencePaths struct{ root, registration, lease, marker string }

// The host locations of the deployment proof. Variables so a test can point a
// Server at an empty tree: a developer account that cannot traverse /etc/gptadmin
// would otherwise make every New(Config{ConfigDir: ...}) look provisioned.
var (
	sequenceRegistrationDir = "/etc/gptadmin/sequence-v1"
	sequenceLeaseDir        = "/run/gptadmin/sequence-v1"
)

func sequenceDomainPaths(cfg Config) (sequencePaths, bool, error) {
	if cfg.ConfigDir == "" {
		return sequencePaths{}, false, nil
	}
	root, err := filepath.Abs(cfg.ConfigDir)
	if err != nil {
		return sequencePaths{}, false, errSequenceProvision
	}
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	} else if !errors.Is(err, os.ErrNotExist) {
		return sequencePaths{}, false, errSequenceProvision
	}
	id := sha256Hex([]byte(root))
	p := sequencePaths{root, filepath.Join(sequenceRegistrationDir, id+".json"),
		filepath.Join(sequenceLeaseDir, id+".json"), filepath.Join(root, sequenceMarker)}
	if _, err := os.Lstat(p.marker); !errors.Is(err, os.ErrNotExist) {
		return p, true, nil
	}
	for _, path := range []string{p.registration, p.lease} {
		_, err := os.Lstat(path)
		if errors.Is(err, os.ErrPermission) {
			// A closed host directory says nothing about this configuration. A Hub
			// that cannot read its registration could never have been provisioned,
			// and a provisioned one is still known by the marker beside its state.
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return p, true, nil
		}
	}
	return p, false, nil
}

func sequenceReadDocument(path string, limit int64, dst any) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return "", errSequenceProvision
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errSequenceProvision
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || !sameSequenceMetadata(info, opened) {
		return "", errSequenceProvision
	}
	raw, err := io.ReadAll(io.LimitReader(file, info.Size()+1))
	if err != nil || int64(len(raw)) != info.Size() || rejectDuplicateJSONKeys(raw) != nil {
		return "", errSequenceProvision
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(dst) != nil || decoder.Decode(new(any)) != io.EOF {
		return "", errSequenceProvision
	}
	return sha256Hex(raw), nil
}

// Pin immutable files. Only the separately authenticated lease may rotate.
func sequenceWitness(paths ...string) (func() bool, error) {
	files := make(map[string]os.FileInfo, len(paths))
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errSequenceProvision
		}
		files[path] = info
	}
	return func() bool {
		for path, expected := range files {
			info, err := os.Lstat(path)
			if err != nil || !os.SameFile(expected, info) || !sameSequenceMetadata(expected, info) {
				return false
			}
		}
		return true
	}, nil
}

func sequenceAuthority(cfg Config, p sequencePaths) (SequenceQueueFence, error) {
	var r SequenceRegistration
	var denied SequenceQueueFence
	if !trustedSequencePath(p.registration) || (cfg.AuthMode != "writer" && cfg.AuthMode != "reader") {
		return denied, errSequenceProvision
	}
	statePath := (&Server{cfg: cfg}).authStatePath()
	unchanged, err := sequenceWitness(p.registration)
	if err != nil {
		return denied, err
	}
	digest, err := sequenceReadDocument(p.registration, authorityHandoffBudget, &r)
	if err != nil || r.ConfigDir != p.root || r.MaxManifestBytes <= 0 || r.MaxManifestBytes > authorityHandoffBudget ||
		len(r.LeaseKey) != ed25519.PublicKeySize || r.PhysicalIdentity == "" || !strings.HasPrefix(r.LocalTarget, "shell:") {
		return denied, errSequenceProvision
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || len(bytes.TrimSpace(boot)) == 0 {
		return denied, errSequenceProvision
	}
	image, err := os.Stat("/proc/self/exe")
	if err != nil || !image.Mode().IsRegular() {
		return denied, errSequenceProvision
	}
	approval := sequenceLeaseApproval{digest, strings.TrimSpace(string(boot)), r.LeaseKey}
	lease, ok := loadSequenceLease(p.lease, approval, sequenceLeasePin{})
	if !ok {
		return denied, errSequenceProvision
	}
	var state authSnapshotState
	if _, err := sequenceReadDocument(statePath, 4096, &state); err != nil || state.Pending || state.LegacyUsed || state.Generation != r.Generation || !sequenceText(state.WriterID) || !sequenceText(state.Digest) || state.Digest != r.AuthorityDigest || state.WriterID != r.AuthorityWriter {
		return denied, errSequenceProvision
	}
	queue := filepath.Join(p.root, taskDatabaseFilename)
	if !sequenceQueueIdentity(queue, r.QueueDevice, r.QueueInode) {
		return denied, errSequenceProvision
	}
	physical, err := sequenceWitness(r.PhysicalIdentity, filepath.Join(filepath.Dir(r.PhysicalIdentity), "shellmcp_ed25519"))
	if err != nil {
		return denied, err
	}
	identity, _, err := handoffLocalExecutor(cfg, r.LocalTarget, r.LocalServerID, r.PhysicalIdentity)
	if err != nil || targetIdentityFromPhysical("h", identity["server_id"], identity["fingerprint"], "") != r.LocalMachine {
		return denied, errSequenceProvision
	}
	// Serialize the observed lease chain, including permanent revocation.
	var mu sync.Mutex
	var revoked bool
	current := func(domain string, generation uint64, epoch, manifest string) bool {
		mu.Lock()
		defer mu.Unlock()
		if revoked {
			return false
		}
		// Writer initialization atomically rewrites even an unchanged state.
		var live authSnapshotState
		_, stateErr := sequenceReadDocument(statePath, 4096, &live)
		running, imageErr := os.Stat("/proc/self/exe")
		valid := stateErr == nil && !live.Pending && !live.LegacyUsed && live.Generation == state.Generation && live.WriterID == state.WriterID &&
			live.Digest == state.Digest && live.ReadOnly == state.ReadOnly && domain == r.Domain && generation == r.Generation && epoch == r.RestoreEpoch && manifest == r.ManifestSHA256 &&
			imageErr == nil && os.SameFile(image, running) && sameSequenceMetadata(image, running) &&
			trustedSequencePath(p.registration) && unchanged() && physical() && sequenceQueueIdentity(queue, r.QueueDevice, r.QueueInode)
		if valid {
			lease, valid = loadSequenceLease(p.lease, approval, lease)
		}
		revoked = !valid
		return valid
	}
	return SequenceQueueFence{Domain: r.Domain, Generation: r.Generation, RestoreEpoch: r.RestoreEpoch,
		LocalPath: r.LocalPath, LocalRole: r.LocalRole, LocalMachine: r.LocalMachine, ManifestSHA256: r.ManifestSHA256,
		MaxManifestBytes: r.MaxManifestBytes, Verifier: r.Verifier, Inventory: r.Inventory, Current: current}, nil
}

// ProvisionStoppedSequenceDomain is run by the actual Hub binary so that
// /proc/self/exe proves the queue reader, not an auxiliary installer.
func ProvisionStoppedSequenceDomain(cfg Config, source string) error {
	p, required, err := sequenceDomainPaths(cfg)
	if err != nil || !required {
		return errSequenceProvision
	}
	lock, err := sequenceRuntimeLock(cfg)
	if err != nil {
		return err
	}
	defer lock.Close()
	fence, err := sequenceAuthority(cfg, p)
	if err != nil {
		return err
	}
	var signed SignedSequenceManifest
	if _, err := sequenceReadDocument(source, fence.MaxManifestBytes, &signed); err != nil {
		return err
	}
	if err := ProvisionSequenceAdmission(p.marker, signed, fence); err != nil {
		return err
	}
	_, err = LoadSequenceAdmission(p.marker, fence)
	return err
}

func startupSequenceAdmission(cfg Config) (*sequenceAdmissionSnapshot, error) {
	p, required, err := sequenceDomainPaths(cfg)
	if err != nil || !required {
		return nil, err
	}
	fence, err := sequenceAuthority(cfg, p)
	if err != nil {
		return nil, err
	}
	marker, err := sequenceWitness(p.marker)
	if err != nil {
		return nil, err
	}
	current := fence.Current
	var invalid atomic.Bool
	fence.Current = func(domain string, generation uint64, epoch, manifest string) bool {
		if !marker() || !current(domain, generation, epoch, manifest) {
			invalid.Store(true)
		}
		return !invalid.Load()
	}
	snapshot, err := LoadSequenceAdmission(p.marker, fence)
	if err != nil || (fence.LocalRole != "current" && fence.LocalRole != "promotable") {
		return nil, errSequenceProvision
	}
	return snapshot, nil
}

// CheckSequenceStartup lets the combined Node stop before starting its worker.
func (s *Server) CheckSequenceStartup() error { return s.requireSequenceQueue() }

func (s *Server) checkSequenceLocalExecutor() error {
	snapshot := s.sequenceAdmissionBindings
	if snapshot == nil || snapshot.provisioned == nil {
		return s.sequenceStartupErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.localExecutors) != 1 {
		return errSequenceProvision
	}
	for _, local := range s.localExecutors {
		if targetIdentityFromPhysical("h", local["server_id"], local["fingerprint"], "") != snapshot.provisioned.localMachine {
			return errSequenceProvision
		}
	}
	return snapshot.RequireQueueFence()
}

func (s *Server) requireSequenceQueue() error {
	if s.sequenceStartupErr != nil {
		return s.sequenceStartupErr
	}
	if snapshot := s.sequenceAdmissionBindings; snapshot != nil && snapshot.provisioned != nil {
		return snapshot.RequireQueueFence()
	}
	return nil
}

func (s *Server) requireSequencePromotion() error {
	if err := s.requireSequenceQueue(); err != nil {
		return err
	}
	if snapshot := s.sequenceAdmissionBindings; snapshot != nil && snapshot.provisioned != nil {
		role := snapshot.provisioned.localRole
		if role != "current" && role != "promotable" {
			return errSequenceProvision
		}
	}
	return nil
}

func (s *Server) sequenceVoterEligible(id, key string) bool {
	if s.requireSequencePromotion() != nil {
		return false
	}
	snapshot := s.sequenceAdmissionBindings
	return snapshot == nil || snapshot.provisioned == nil || (key != "" && snapshot.provisioned.voters[id] == key)
}

// Offline handoff operates on a different binary and can replace the authority
// generation. It cannot inherit the running Hub's proof.
func refuseSequenceHandoff(cfg Config) error {
	if _, required, err := sequenceDomainPaths(cfg); required || err != nil {
		return errSequenceProvision
	}
	return nil
}
