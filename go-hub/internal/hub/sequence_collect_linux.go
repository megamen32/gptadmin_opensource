package hub

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Observation supplies facts, never the deployment inventory or assertions
// about reachability, offer enforcement, or isolated recovery paths.
type sequenceObservation struct {
	ConfigDir, RegistryStateFile, PhysicalIdentity, Executable       string
	BootID, LocalTarget, LocalServerID, LocalMachine, ArtifactSHA256 string
	QueueDevice, QueueInode, Generation                              uint64
	AuthorityWriter, AuthorityDigest                                 string
}

type sequenceProposal struct {
	LocalRole, LocalPath string
	Verifier, LeaseKey   ed25519.PublicKey
	MaxManifestBytes     int64
	Inventory            map[string][]SequenceOwnerPath
	Manifest             SequenceManifest
}

func observeSequenceHost(root, registry, physical, executable string) (sequenceObservation, sequencePaths, error) {
	var o sequenceObservation
	cfg := Config{ConfigDir: root, RegistryStateFile: registry}
	p, _, err := sequenceDomainPaths(cfg)
	if err != nil || p.root != root || !sequenceAbsolute(root) || !sequenceAbsolute(registry) || !sequenceAbsolute(physical) || !sequenceAbsolute(executable) {
		return o, p, errors.New("canonical configuration directory and absolute host paths required")
	}
	statePath := (&Server{cfg: cfg}).authStatePath()
	stable, err := sequenceWitness(executable, statePath, registry, physical, filepath.Join(filepath.Dir(physical), "shellmcp_ed25519"))
	if err != nil {
		return o, p, err
	}
	var st syscall.Stat_t
	queue := filepath.Join(root, taskDatabaseFilename)
	if syscall.Lstat(queue, &st) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Ino == 0 {
		return o, p, errors.New("regular queue database required")
	}
	var state authSnapshotState
	if _, err := sequenceReadDocument(statePath, 4096, &state); err != nil || state.Pending || state.LegacyUsed || state.Generation == 0 || !sequenceText(state.WriterID) || !sequenceText(state.Digest) {
		return o, p, errors.New("committed authority state required")
	}
	var disk struct {
		Name     string `json:"name"`
		ServerID string `json:"server_id"`
	}
	if err := handoffReadJSON(physical, &disk, false, 16<<10); err != nil || !sequenceText(disk.Name) || !sequenceText(disk.ServerID) {
		return o, p, errors.New("physical executor identity required")
	}
	target := "shell:" + disk.Name
	identity, _, err := handoffLocalExecutor(cfg, target, disk.ServerID, physical)
	if err != nil {
		return o, p, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || !sequenceText(strings.TrimSpace(string(boot))) {
		return o, p, errors.New("host boot ID unavailable")
	}
	artifact, err := handoffFileDigest(executable)
	if err != nil || !stable() || !sequenceQueueIdentity(queue, uint64(st.Dev), uint64(st.Ino)) {
		return o, p, errors.New("host evidence unavailable or changed during collection")
	}
	return sequenceObservation{
		ConfigDir: root, RegistryStateFile: registry, PhysicalIdentity: physical, Executable: executable,
		BootID: strings.TrimSpace(string(boot)), LocalTarget: target, LocalServerID: disk.ServerID,
		LocalMachine:   targetIdentityFromPhysical("h", identity["server_id"], identity["fingerprint"], ""),
		ArtifactSHA256: artifact, QueueDevice: uint64(st.Dev), QueueInode: uint64(st.Ino),
		Generation: state.Generation, AuthorityWriter: state.WriterID, AuthorityDigest: state.Digest,
	}, p, nil
}

func SequenceHostEvidence(root, registry, physical, executable string) ([]byte, error) {
	o, _, err := observeSequenceHost(root, registry, physical, executable)
	if err != nil {
		return nil, err
	}
	return json.Marshal(o)
}

func sequenceRequestFor(o sequenceObservation, plan sequenceProposal, previous *SequenceOwnerLease, now time.Time, expires int64) sequenceRequest {
	m := plan.Manifest
	r := SequenceRegistration{
		ConfigDir: o.ConfigDir, Domain: m.Domain, RestoreEpoch: m.RestoreEpoch, ManifestSHA256: m.Digest(),
		QueueDevice: o.QueueDevice, QueueInode: o.QueueInode, Generation: o.Generation,
		AuthorityDigest: o.AuthorityDigest, AuthorityWriter: o.AuthorityWriter,
		LocalRole: plan.LocalRole, LocalPath: plan.LocalPath, LocalMachine: o.LocalMachine,
		LocalTarget: o.LocalTarget, LocalServerID: o.LocalServerID, PhysicalIdentity: o.PhysicalIdentity,
		Verifier: plan.Verifier, LeaseKey: plan.LeaseKey, Inventory: plan.Inventory, MaxManifestBytes: plan.MaxManifestBytes,
	}
	return sequenceRequest{Registration: r, Manifest: m, Executable: o.Executable, RegistryStateFile: o.RegistryStateFile,
		BootID: o.BootID, IssuedAt: now.Unix(), ExpiresAt: expires, Previous: previous}
}

// Never take the predecessor or a replacement manifest from the renewal caller.
func installedSequenceProposal(p sequencePaths) (sequenceProposal, *SequenceOwnerLease, error) {
	var plan sequenceProposal
	var r SequenceRegistration
	var signed SignedSequenceManifest
	var old SequenceOwnerLease
	if !trustedSequencePath(p.registration) || !trustedSequencePath(p.lease) {
		return plan, nil, errSequenceProvision
	}
	if _, err := sequenceReadDocument(p.registration, authorityHandoffBudget, &r); err != nil || !sequenceDigest(r.ManifestSHA256) || r.MaxManifestBytes <= 0 || r.MaxManifestBytes > authorityHandoffBudget || len(r.Verifier) != ed25519.PublicKeySize {
		return plan, nil, errSequenceProvision
	}
	if _, err := sequenceReadDocument(p.marker, r.MaxManifestBytes, &signed); err != nil || signed.Manifest.Digest() != r.ManifestSHA256 || !ed25519.Verify(r.Verifier, signed.Manifest.SigningBytes(), signed.Signature) {
		return plan, nil, errors.New("installed signed manifest required")
	}
	if _, err := sequenceReadDocument(p.lease, authorityHandoffBudget, &old); err != nil {
		return plan, nil, err
	}
	plan = sequenceProposal{LocalRole: r.LocalRole, LocalPath: r.LocalPath, Verifier: r.Verifier, LeaseKey: r.LeaseKey,
		MaxManifestBytes: r.MaxManifestBytes, Inventory: r.Inventory, Manifest: signed.Manifest}
	return plan, &old, nil
}

func CollectSequenceRequest(root, registry, physical, executable, proposal string, expires int64) ([]byte, error) {
	o, p, err := observeSequenceHost(root, registry, physical, executable)
	if err != nil {
		return nil, err
	}
	var plan sequenceProposal
	var previous *SequenceOwnerLease
	if proposal == "" {
		plan, previous, err = installedSequenceProposal(p)
	} else {
		if !sequenceAbsolute(proposal) || !sequenceAbsent(p.lease) || !sequenceAbsent(p.marker) {
			return nil, errors.New("initial collection needs an absolute proposal path and no existing deployment")
		}
		err = readSequenceProposal(proposal, &plan)
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	q := sequenceRequestFor(o, plan, previous, now, expires)
	if !sequenceCoverage(sequenceReviewFence(q.Registration), q.Manifest, o.ArtifactSHA256) {
		return nil, errors.New("supplied inventory and evidence do not cover this installed reader")
	}
	if previous != nil {
		registration, _ := json.Marshal(q.Registration)
		if err := sequenceEnsureDocument(p.registration, registration, false); err != nil {
			return nil, err
		}
		prior, _ := json.Marshal(previous)
		if err := sequenceEnsureDocument(p.lease, prior, false); err != nil {
			return nil, err
		}
	}
	key, err := sequenceReviewKey()
	if err != nil {
		return nil, err
	}
	if err := checkSequenceProposal(q, key, now); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(q)
	if err != nil || len(raw) > authorityHandoffBudget {
		return nil, errSequenceProvision
	}
	return raw, nil
}
