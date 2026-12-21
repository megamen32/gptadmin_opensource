package hub

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const sequenceReviewer = "/etc/gptadmin/sequence-v1/reviewer.pub"
const sequenceReviewPrefix = "bezauthority/sequence-review/v1\x00"

// The independent controller signs the exact request bytes, including the
// restore fence, complete inventory, evidence, author grants and lease window.
type sequenceRequest struct {
	Registration                          SequenceRegistration
	Manifest                              SequenceManifest
	Executable, RegistryStateFile, BootID string
	IssuedAt, ExpiresAt                   int64
	Previous                              *SequenceOwnerLease
}

type sequenceEnvelope struct {
	Request, Approval, ManifestSignature, LeaseSignature []byte
}

type sequenceGrant struct {
	request      sequenceRequest
	registration []byte
	manifest     SignedSequenceManifest
	lease        SequenceOwnerLease
	artifact     string
}

func sequenceAbsolute(path string) bool {
	return sequenceText(path) && filepath.IsAbs(path) && filepath.Clean(path) == path
}

func sequenceInput(path string, limit int64, private bool) ([]byte, error) {
	if !sequenceAbsolute(path) || (private && !trustedSequencePath(path)) {
		return nil, errors.New("expected absolute input path and protected signing material")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit || (private && info.Mode().Perm()&0077 != 0) {
		return nil, fmt.Errorf("invalid sequence input: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !sameSequenceMetadata(info, opened) {
		return nil, errSequenceProvision
	}
	raw, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err != nil || int64(len(raw)) != info.Size() {
		return nil, errSequenceProvision
	}
	return raw, nil
}

func sequenceReviewed(e sequenceEnvelope, reviewer ed25519.PublicKey) (sequenceGrant, error) {
	var g sequenceGrant
	if len(reviewer) != ed25519.PublicKeySize || !ed25519.Verify(reviewer, append([]byte(sequenceReviewPrefix), e.Request...), e.Approval) {
		return g, errors.New("independent sequence approval missing or invalid")
	}
	d := json.NewDecoder(bytes.NewReader(e.Request))
	d.DisallowUnknownFields()
	if !utf8.Valid(e.Request) || rejectDuplicateJSONKeys(e.Request) != nil || d.Decode(&g.request) != nil || d.Decode(new(any)) != io.EOF {
		return g, errors.New("invalid approved request JSON")
	}
	q := g.request
	r := q.Registration
	if len(r.Verifier) != ed25519.PublicKeySize || len(r.LeaseKey) != ed25519.PublicKeySize || bytes.Equal(r.Verifier, r.LeaseKey) || bytes.Equal(reviewer, r.Verifier) || bytes.Equal(reviewer, r.LeaseKey) {
		return g, errors.New("reviewer, verifier and lease keys must be distinct")
	}
	for _, item := range q.Manifest.Bindings {
		a := item.Binding.Author
		if bytes.Equal(a, reviewer) || bytes.Equal(a, r.Verifier) || bytes.Equal(a, r.LeaseKey) {
			return g, errors.New("binding author cannot approve or issue deployment")
		}
	}
	if !sequenceAbsolute(r.ConfigDir) || !sequenceAbsolute(r.PhysicalIdentity) || !sequenceAbsolute(q.Executable) || !sequenceAbsolute(q.RegistryStateFile) ||
		!sequenceText(q.BootID) || !sequenceText(r.AuthorityWriter) || !sequenceText(r.AuthorityDigest) || !sequenceText(r.LocalServerID) ||
		!strings.HasPrefix(r.LocalTarget, "shell:") || r.QueueInode == 0 || (r.LocalRole != "current" && r.LocalRole != "promotable") ||
		r.MaxManifestBytes <= 0 || r.MaxManifestBytes > authorityHandoffBudget || q.Manifest.Digest() != r.ManifestSHA256 ||
		q.IssuedAt < q.Manifest.IssuedAt || q.ExpiresAt > q.Manifest.ExpiresAt {
		return g, errors.New("incomplete registration or lease outside approved manifest")
	}
	for _, p := range r.Inventory[r.LocalRole] {
		if p.Path == r.LocalPath && p.Machine == r.LocalMachine && !p.Isolated {
			g.artifact = p.ArtifactSHA256
		}
	}
	g.registration, _ = json.Marshal(r)
	g.manifest = SignedSequenceManifest{Manifest: q.Manifest, Signature: e.ManifestSignature}
	g.lease = SequenceOwnerLease{RegistrationSHA256: sha256Hex(g.registration), BootID: q.BootID, IssuedAt: q.IssuedAt, ExpiresAt: q.ExpiresAt, Signature: e.LeaseSignature}
	return g, nil
}

func (g sequenceGrant) validate(now time.Time) error {
	r := g.request.Registration
	f := SequenceQueueFence{Domain: r.Domain, Generation: r.Generation, RestoreEpoch: r.RestoreEpoch, LocalRole: r.LocalRole, LocalPath: r.LocalPath, LocalMachine: r.LocalMachine, ManifestSHA256: r.ManifestSHA256, Inventory: r.Inventory, Verifier: r.Verifier,
		Current: func(domain string, generation uint64, epoch, digest string) bool {
			return domain == r.Domain && generation == r.Generation && epoch == r.RestoreEpoch && digest == r.ManifestSHA256 && g.lease.IssuedAt <= now.Unix() && now.Unix() < g.lease.ExpiresAt
		}}
	if _, err := sequencePlan(f, g.manifest, g.artifact, now.Unix()); err != nil {
		return err
	}
	raw, _ := json.Marshal(g.manifest)
	if int64(len(raw)) > r.MaxManifestBytes || int64(len(g.registration)) > authorityHandoffBudget {
		return errors.New("sequence document exceeds approved budget")
	}
	a := sequenceLeaseApproval{g.lease.RegistrationSHA256, g.lease.BootID, r.LeaseKey}
	if _, ok := sequenceLeaseDeadline(a, sequenceLeasePin{}, g.lease, now); !ok {
		return errors.New("invalid or inactive lease")
	}
	if old := g.request.Previous; old != nil {
		if _, ok := sequenceLeaseDeadline(a, sequenceLeasePin{}, *old, now); !ok || old.IssuedAt >= g.lease.IssuedAt || old.ExpiresAt >= g.lease.ExpiresAt {
			return errors.New("renewal requires a live matching predecessor and advances both timestamps")
		}
	}
	return nil
}

func loadReviewedSequence(e sequenceEnvelope) (sequenceGrant, error) {
	if !trustedSequencePath(sequenceReviewer) {
		return sequenceGrant{}, errors.New("missing trusted " + sequenceReviewer)
	}
	key, err := sequenceInput(sequenceReviewer, ed25519.PublicKeySize, false)
	if err != nil {
		return sequenceGrant{}, err
	}
	return sequenceReviewed(e, key)
}

func sequenceSign(path string, expected ed25519.PublicKey, message []byte) ([]byte, error) {
	seed, err := sequenceInput(path, ed25519.SeedSize, true)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("expected protected raw Ed25519 seed")
	}
	defer clear(seed)
	key := ed25519.NewKeyFromSeed(seed)
	defer clear(key)
	if !key.Public().(ed25519.PublicKey).Equal(expected) {
		return nil, errors.New("signing key differs from approval")
	}
	return ed25519.Sign(key, message), nil
}

// IssueSequenceBundle returns public material only. Renewal reuses the signed
// manifest so the verifier's private key is not needed after initial issuance.
func IssueSequenceBundle(request, approval, manifestSource, leaseSeed string, renew bool) ([]byte, error) {
	var e sequenceEnvelope
	var err error
	e.Request, err = sequenceInput(request, authorityHandoffBudget, false)
	if err != nil {
		return nil, err
	}
	e.Approval, err = sequenceInput(approval, ed25519.SignatureSize, false)
	if err != nil {
		return nil, err
	}
	g, err := loadReviewedSequence(e)
	if err != nil {
		return nil, err
	}
	if renew != (g.request.Previous != nil) {
		return nil, errors.New("previous lease required only for renew")
	}
	r := g.request.Registration
	if renew {
		var signed SignedSequenceManifest
		if _, err := sequenceReadDocument(manifestSource, r.MaxManifestBytes, &signed); err != nil || signed.Manifest.Digest() != r.ManifestSHA256 {
			return nil, errors.New("approved signed manifest required")
		}
		e.ManifestSignature = signed.Signature
	} else {
		e.ManifestSignature, err = sequenceSign(manifestSource, r.Verifier, g.manifest.Manifest.SigningBytes())
		if err != nil {
			return nil, err
		}
	}
	e.LeaseSignature, err = sequenceSign(leaseSeed, r.LeaseKey, g.lease.SigningBytes())
	if err != nil {
		return nil, err
	}
	g.manifest.Signature, g.lease.Signature = e.ManifestSignature, e.LeaseSignature
	if err := g.validate(time.Now()); err != nil {
		return nil, err
	}
	return json.Marshal(e)
}
