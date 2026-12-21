package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func sequenceHostProof(g sequenceGrant, p sequencePaths, cfg Config) (func() bool, error) {
	r := g.request.Registration
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(string(boot)) != g.lease.BootID {
		return nil, errors.New("approved boot differs from running host")
	}
	statePath := (&Server{cfg: cfg}).authStatePath()
	witness, err := sequenceWitness(sequenceReviewer, g.request.Executable, statePath, r.PhysicalIdentity, filepath.Join(filepath.Dir(r.PhysicalIdentity), "shellmcp_ed25519"))
	if err != nil {
		return nil, err
	}
	digest, err := handoffFileDigest(g.request.Executable)
	if err != nil || digest != g.artifact {
		return nil, errors.New("installed queue reader differs from approved artifact")
	}
	var state authSnapshotState
	if _, err := sequenceReadDocument(statePath, 4096, &state); err != nil || state.Pending || state.LegacyUsed || state.Generation != r.Generation || state.WriterID != r.AuthorityWriter || state.Digest != r.AuthorityDigest {
		return nil, errors.New("authority state differs from approved generation")
	}
	identity, _, err := handoffLocalExecutor(cfg, r.LocalTarget, r.LocalServerID, r.PhysicalIdentity)
	if err != nil || targetIdentityFromPhysical("h", identity["server_id"], identity["fingerprint"], "") != r.LocalMachine {
		return nil, errors.New("local executor differs from approved machine")
	}
	return func() bool {
		return witness() && sequenceQueueIdentity(filepath.Join(p.root, taskDatabaseFilename), r.QueueDevice, r.QueueInode)
	}, nil
}

func sequenceAbsent(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

func sequenceEnsureDocument(path string, raw []byte, create bool) error {
	if create && sequenceAbsent(path) {
		return handoffAtomicFile(path, raw, 0644)
	}
	if !trustedSequencePath(path) {
		return errSequenceProvision
	}
	existing, err := sequenceInput(path, int64(len(raw)), false)
	if err != nil || !bytes.Equal(raw, existing) {
		return errors.New("refusing changed sequence document: " + path)
	}
	return nil
}

// Stage and sync first. Recheck the live grant and pinned files immediately
// before the single rename that exposes the new inode to running readers.
func publishSequenceLease(p sequencePaths, g sequenceGrant, hostCurrent func() bool) error {
	dir, err := os.Open(filepath.Dir(p.lease))
	if err != nil {
		return err
	}
	defer dir.Close()
	for path := dir.Name(); ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
			return errors.New("untrusted lease directory")
		}
		if path == "/" {
			break
		}
	}
	f, err := os.CreateTemp(dir.Name(), ".sequence-lease-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	raw, err := json.Marshal(g.lease)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		return err
	}
	if err := f.Chmod(0644); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if old := g.request.Previous; old != nil {
		prior, _ := json.Marshal(old)
		if err := sequenceEnsureDocument(p.lease, prior, false); err != nil {
			return err
		}
	} else if !sequenceAbsent(p.lease) {
		return errors.New("initial issue cannot replace a lease")
	}
	if !hostCurrent() || !trustedSequencePath(f.Name()) {
		return errSequenceProvision
	}
	now := time.Now().Unix()
	if now < g.lease.IssuedAt || now >= g.lease.ExpiresAt || (g.request.Previous != nil && now >= g.request.Previous.ExpiresAt) {
		return errors.New("lease window changed before publication")
	}
	if err := os.Rename(f.Name(), p.lease); err != nil {
		return err
	}
	return dir.Sync()
}

// PublishSequenceBundle serializes publishers independently of the Hub's
// runtime lock. Only first installation requires a stopped runtime.
func PublishSequenceBundle(bundle string) (string, error) {
	if os.Geteuid() != 0 || !sequenceAbsolute(bundle) {
		return "", errors.New("publish requires root and an absolute bundle path")
	}
	dir, err := os.Open(filepath.Dir(sequenceReviewer))
	if err != nil {
		return "", err
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return "", err
	}
	var e sequenceEnvelope
	if _, err := sequenceReadDocument(bundle, 2*authorityHandoffBudget, &e); err != nil {
		return "", err
	}
	g, err := loadReviewedSequence(e)
	if err != nil {
		return "", err
	}
	if err := g.validate(time.Now()); err != nil {
		return "", err
	}
	r := g.request.Registration
	cfg := Config{ConfigDir: r.ConfigDir, RegistryStateFile: g.request.RegistryStateFile}
	p, _, err := sequenceDomainPaths(cfg)
	if err != nil || p.root != r.ConfigDir {
		return "", errors.New("expected canonical configuration directory")
	}
	initial := g.request.Previous == nil
	if initial {
		lock, err := sequenceRuntimeLock(cfg)
		if err != nil {
			return "", err
		}
		defer lock.Close()
		if !sequenceAbsent(p.lease) || !sequenceAbsent(p.marker) {
			return "", errors.New("existing deployment requires renewal")
		}
	}
	host, err := sequenceHostProof(g, p, cfg)
	if err != nil {
		return "", err
	}
	if !host() {
		return "", errors.New("queue or installation changed")
	}
	manifestPath := filepath.Join(dir.Name(), r.ManifestSHA256+".manifest.json")
	manifest, _ := json.Marshal(g.manifest)
	if initial {
		if err := sequenceEnsureDocument(p.registration, g.registration, true); err != nil {
			return "", err
		}
		if err := sequenceEnsureDocument(manifestPath, manifest, true); err != nil {
			return "", err
		}
	}
	paths := []string{p.registration, manifestPath}
	if !initial {
		paths = append(paths, p.marker, p.lease)
	}
	pinned, err := sequenceWitness(paths...)
	if err != nil {
		return "", err
	}
	if err := sequenceEnsureDocument(p.registration, g.registration, false); err != nil {
		return "", err
	}
	if err := sequenceEnsureDocument(manifestPath, manifest, false); err != nil {
		return "", err
	}
	if !initial {
		var installed SignedSequenceManifest
		if _, err := sequenceReadDocument(p.marker, r.MaxManifestBytes, &installed); err != nil || installed.Manifest.Digest() != r.ManifestSHA256 || !bytes.Equal(installed.Signature, g.manifest.Signature) {
			return "", errors.New("installed sequence admission changed")
		}
	}
	current := func() bool { return host() && pinned() && trustedSequencePath(p.registration) }
	if err := publishSequenceLease(p, g, current); err != nil {
		return "", err
	}
	return manifestPath, nil
}
