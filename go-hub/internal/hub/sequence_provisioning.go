package hub

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

// SequenceQueueFence comes from the deployment/restore authority, never from
// the file it authenticates. Inventory lists every path, including isolated
// paths. A role with no readers still needs an explicit empty list.
type SequenceQueueFence struct {
	Domain, RestoreEpoch, LocalRole, LocalPath, LocalMachine string
	Generation                                               uint64
	ManifestSHA256                                           string
	MaxManifestBytes                                         int64
	Verifier                                                 ed25519.PublicKey
	Inventory                                                map[string][]SequenceOwnerPath
	// Current uses local files only; never call peers or take Hub locks.
	// Revoke before changing the inventory, image, state, isolation or pins.
	Current func(domain string, generation uint64, restoreEpoch, manifestSHA256 string) bool
}

type SequenceOwnerPath struct {
	Path, Machine, ArtifactSHA256 string
	NodeKeySHA256                 string `json:",omitempty"` // required for Raft candidates
	Isolated                      bool
}

// SequenceBinding pins the author key to one authenticated OAuth lineage.
// The deployment authority approves the entire set, not just the author key.
type SequenceBinding struct {
	Subject, Client, Connection string
	Author                      ed25519.PublicKey
	Target, Machine             string
}

// Selector is independent of evidence renewal, queue promotion and order.
// Reassigning any component necessarily creates a different selector, even
// after a restore or on a replica that never saw the original record.
func (b SequenceBinding) Selector() string {
	raw, _ := json.Marshal([]any{"bezauthority/sequence-binding/v1", b})
	return sha256Hex(raw)
}

type SequenceSignedBinding struct {
	Binding   SequenceBinding
	Signature []byte // author's Ed25519 signature over the ASCII selector
}

type SequenceOwnerEvidence struct {
	Role string
	SequenceOwnerPath
	Reachable, OfferEnforced, IsolationEnforced bool
	// The verifier attests the installed artifact and tested offer behavior,
	// or an enforced exclusion from both queue reads and offers.
}

type SequenceManifest struct {
	Domain, RestoreEpoch string
	Generation           uint64
	IssuedAt, ExpiresAt  int64 // Unix seconds, intersection of all owner leases
	Owners               []SequenceOwnerEvidence
	Bindings             []SequenceSignedBinding
}

// SigningBytes commits the independent verifier to the exact inventory,
// installation evidence, deployment generation and authorized mappings.
func (m SequenceManifest) SigningBytes() []byte {
	raw, _ := json.Marshal([]any{"bezauthority/sequence-inventory/v1", m})
	return raw
}

func (m SequenceManifest) Digest() string { return sha256Hex(m.SigningBytes()) }

type SignedSequenceManifest struct {
	Manifest  SequenceManifest
	Signature []byte
}

type sequenceProvisionedBindings struct {
	domain                             string
	localRole, localPath, localMachine string
	voters                             map[string]string
	records                            map[string]sequenceAdmissionRecord
	executors                          map[string]string
	current                            func() bool
}

var errSequenceProvision = errors.New("sequence admission deployment proof unavailable or invalid")

// RequireQueueFence is for the queue-open, promotion and restore boundaries
// of a provisioned domain. A missing snapshot must never mean legacy there.
func (snapshot *sequenceAdmissionSnapshot) RequireQueueFence() error {
	if snapshot == nil || snapshot.provisioned == nil || !snapshot.provisioned.current() {
		return errSequenceProvision
	}
	return nil
}

func sequenceText(s string) bool {
	return s != "" && utf8.ValidString(s) && strings.TrimSpace(s) == s && !strings.ContainsRune(s, 0)
}

func sequenceDigest(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func sequenceMachine(s string) bool {
	return strings.HasPrefix(s, "h") && sequenceDigest(s[1:])
}

func sequenceCoverage(f SequenceQueueFence, m SequenceManifest, installed string) bool {
	roles := [...]string{"current", "promotable", "recovery", "rollback", "offline_restore"}
	if len(f.Inventory) != len(roles) || len(f.Inventory["current"]) == 0 {
		return false
	}
	type ownerKey struct{ role, path string }
	remaining := make(map[ownerKey]SequenceOwnerPath)
	for _, role := range roles {
		paths := f.Inventory[role]
		if paths == nil {
			return false
		}
		for _, p := range paths {
			key := ownerKey{role, p.Path}
			if _, duplicate := remaining[key]; duplicate || !sequenceText(p.Path) || !sequenceMachine(p.Machine) || !sequenceDigest(p.ArtifactSHA256) {
				return false
			}
			remaining[key] = p
		}
	}
	local, active := false, false
	for _, e := range m.Owners {
		key := ownerKey{e.Role, e.Path}
		if p, ok := remaining[key]; !ok || p != e.SequenceOwnerPath {
			return false
		}
		delete(remaining, key)
		if e.Isolated != e.IsolationEnforced {
			return false
		}
		if e.Isolated {
			continue
		}
		if !e.Reachable || !e.OfferEnforced {
			return false
		}
		active = active || e.Role == "current"
		if e.Role == f.LocalRole && e.Path == f.LocalPath && e.Machine == f.LocalMachine && e.ArtifactSHA256 == installed {
			local = true
		}
	}
	return active && local && len(remaining) == 0
}

func sequencePlan(f SequenceQueueFence, signed SignedSequenceManifest, installed string, now int64) (*sequenceProvisionedBindings, error) {
	m := signed.Manifest
	if !sequenceText(f.Domain) || !sequenceText(f.RestoreEpoch) || f.Generation == 0 || f.Current == nil ||
		m.Domain != f.Domain || m.Generation != f.Generation || m.RestoreEpoch != f.RestoreEpoch ||
		m.IssuedAt <= 0 || now < m.IssuedAt || now >= m.ExpiresAt || len(m.Bindings) == 0 ||
		len(f.Verifier) != ed25519.PublicKeySize || m.Digest() != f.ManifestSHA256 ||
		!ed25519.Verify(f.Verifier, m.SigningBytes(), signed.Signature) || !sequenceCoverage(f, m, installed) {
		return nil, errSequenceProvision
	}
	p := &sequenceProvisionedBindings{records: make(map[string]sequenceAdmissionRecord), executors: make(map[string]string),
		domain: f.Domain, localRole: f.LocalRole, localPath: f.LocalPath, localMachine: f.LocalMachine, voters: make(map[string]string)}
	for _, owner := range m.Owners {
		if owner.Isolated || (owner.Role != "current" && owner.Role != "promotable") || owner.NodeKeySHA256 == "" {
			continue
		}
		if !sequenceDigest(owner.NodeKeySHA256) || p.voters[owner.Path] != "" {
			return nil, errSequenceProvision
		}
		p.voters[owner.Path] = owner.NodeKeySHA256
	}
	type lineage struct{ subject, client, connection string }
	authors := make(map[lineage]string)
	for _, item := range m.Bindings {
		b := item.Binding
		selector := b.Selector()
		name, shell := strings.CutPrefix(b.Target, "shell:")
		if !shell || !sequenceText(name) || canonicalShellQueueName(name) != name || !sequenceMachine(b.Machine) ||
			!sequenceText(b.Subject) || !sequenceText(b.Client) || !sequenceText(b.Connection) || strings.HasPrefix(b.Connection, "legacy-bearer:") ||
			len(b.Author) != ed25519.PublicKeySize || !ed25519.Verify(b.Author, []byte(selector), item.Signature) {
			return nil, errSequenceProvision
		}
		key := lineage{b.Subject, b.Client, b.Connection}
		if author, found := authors[key]; found && author != string(b.Author) {
			return nil, errSequenceProvision
		}
		if pin := p.executors[b.Target]; pin != "" && pin != b.Machine {
			return nil, errSequenceProvision
		}
		if _, duplicate := p.records[selector]; duplicate {
			return nil, errSequenceProvision
		}
		authors[key] = string(b.Author)
		p.executors[b.Target] = b.Machine
		p.records[selector] = sequenceAdmissionRecord{Selector: selector, Target: b.Target, Machine: b.Machine,
			Subject: b.Subject, Client: b.Client, Connection: b.Connection}
	}
	return p, nil
}

// ProvisionSequenceAdmission installs an authority-approved file atomically.
// The deployment controller must hold the domain's exclusive update fence.
func ProvisionSequenceAdmission(path string, signed SignedSequenceManifest, fence SequenceQueueFence) error {
	if _, err := sequenceDeployment(signed, fence); err != nil {
		return err
	}
	raw, err := json.Marshal(signed)
	if err != nil || int64(len(raw)) > fence.MaxManifestBytes {
		return errSequenceProvision
	}
	return handoffAtomicFile(path, raw, 0600)
}

// LoadSequenceAdmission must succeed before opening queue state, including
// promotion and restore. Never downgrade a failed load to an empty snapshot.
func LoadSequenceAdmission(path string, fence SequenceQueueFence) (*sequenceAdmissionSnapshot, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errSequenceProvision
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > fence.MaxManifestBytes {
		return nil, errSequenceProvision
	}
	raw, err := io.ReadAll(io.LimitReader(file, info.Size()))
	if err != nil || int64(len(raw)) != info.Size() || !utf8.Valid(raw) || rejectDuplicateJSONKeys(raw) != nil {
		return nil, errSequenceProvision
	}
	var signed SignedSequenceManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&signed) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errSequenceProvision
	}
	return sequenceDeployment(signed, fence)
}

func sequenceDeployment(signed SignedSequenceManifest, f SequenceQueueFence) (*sequenceAdmissionSnapshot, error) {
	// A pathname returned by os.Executable can name a replacement image.
	// Only attest the running inode on platforms where we can open it.
	if runtime.GOOS != "linux" {
		return nil, errSequenceProvision
	}
	installed, err := handoffFileDigest("/proc/self/exe")
	if err != nil {
		return nil, errSequenceProvision
	}
	loaded := time.Now()
	p, err := sequencePlan(f, signed, installed, loaded.Unix())
	if err != nil {
		return nil, err
	}
	start, end := signed.Manifest.IssuedAt, signed.Manifest.ExpiresAt
	deadline := loaded.Add(time.Unix(end, 0).Sub(loaded))
	p.current = func() bool {
		now := time.Now()
		return start <= now.Unix() && now.Unix() < end && now.Before(deadline) && f.Current(f.Domain, f.Generation, f.RestoreEpoch, f.ManifestSHA256)
	}
	snapshot := &sequenceAdmissionSnapshot{provisioned: p}
	if err := snapshot.RequireQueueFence(); err != nil {
		return nil, err
	}
	return snapshot, nil
}
