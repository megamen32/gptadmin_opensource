package hub

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"
)

func sequenceReviewKey() (ed25519.PublicKey, error) {
	if !trustedSequencePath(sequenceReviewer) {
		return nil, errors.New("missing trusted " + sequenceReviewer)
	}
	key, err := sequenceInput(sequenceReviewer, ed25519.PublicKeySize, false)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("expected pinned raw reviewer public key")
	}
	return key, nil
}

func readSequenceProposal(path string, dst any) error {
	raw, err := sequenceInput(path, authorityHandoffBudget, false)
	if err != nil {
		return err
	}
	return decodeSequenceProposal(raw, dst)
}

func decodeSequenceProposal(raw []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if !utf8.Valid(raw) || rejectDuplicateJSONKeys(raw) != nil || d.Decode(dst) != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("invalid sequence proposal JSON")
	}
	return nil
}

func sequenceReviewFence(r SequenceRegistration) SequenceQueueFence {
	return SequenceQueueFence{LocalRole: r.LocalRole, LocalPath: r.LocalPath, LocalMachine: r.LocalMachine, Inventory: r.Inventory}
}

func checkSequenceAuthor(b SequenceBinding) error {
	name, shell := strings.CutPrefix(b.Target, "shell:")
	if !shell || !sequenceText(name) || canonicalShellQueueName(name) != name || !sequenceMachine(b.Machine) ||
		!sequenceText(b.Subject) || !sequenceText(b.Client) || !sequenceText(b.Connection) || strings.HasPrefix(b.Connection, "legacy-bearer:") || len(b.Author) != ed25519.PublicKeySize {
		return errors.New("expected an exact OAuth lineage, author and physical shell target")
	}
	return nil
}

// Authorize only the selector, never the deployment or the review request.
func SignSequenceBinding(path, seed string) ([]byte, error) {
	var b SequenceBinding
	if err := readSequenceProposal(path, &b); err != nil {
		return nil, err
	}
	if err := checkSequenceAuthor(b); err != nil {
		return nil, err
	}
	sig, err := sequenceSign(seed, b.Author, []byte(b.Selector()))
	if err != nil {
		return nil, err
	}
	return json.Marshal(SequenceSignedBinding{Binding: b, Signature: sig})
}

// Before issuance there is no verifier signature or new lease. Check the
// proposal without creating either; issuance and publication still validate both.
func checkSequenceProposal(q sequenceRequest, reviewer ed25519.PublicKey, now time.Time) error {
	r, m := q.Registration, q.Manifest
	if len(r.Verifier) != ed25519.PublicKeySize || len(r.LeaseKey) != ed25519.PublicKeySize || bytes.Equal(r.Verifier, r.LeaseKey) || bytes.Equal(reviewer, r.Verifier) || bytes.Equal(reviewer, r.LeaseKey) {
		return errors.New("independent reviewer, verifier and lease keys required")
	}
	if !sequenceAbsolute(r.ConfigDir) || !sequenceAbsolute(r.PhysicalIdentity) || !sequenceAbsolute(q.Executable) || !sequenceAbsolute(q.RegistryStateFile) ||
		!sequenceText(q.BootID) || !sequenceText(r.AuthorityWriter) || !sequenceText(r.AuthorityDigest) || !sequenceText(r.LocalServerID) ||
		!strings.HasPrefix(r.LocalTarget, "shell:") || r.QueueInode == 0 || (r.LocalRole != "current" && r.LocalRole != "promotable") ||
		!sequenceText(r.Domain) || !sequenceText(r.RestoreEpoch) || r.Generation == 0 || r.Domain != m.Domain || r.Generation != m.Generation || r.RestoreEpoch != m.RestoreEpoch || m.Digest() != r.ManifestSHA256 {
		return errors.New("incomplete or inconsistent host registration and manifest")
	}
	if m.IssuedAt <= 0 || q.IssuedAt < m.IssuedAt || q.IssuedAt > now.Unix() || q.ExpiresAt <= now.Unix() || q.ExpiresAt > m.ExpiresAt {
		return errors.New("active lease within manifest window required")
	}
	sized, _ := json.Marshal(SignedSequenceManifest{Manifest: m, Signature: make([]byte, ed25519.SignatureSize)})
	if r.MaxManifestBytes < int64(len(sized)) || r.MaxManifestBytes > authorityHandoffBudget {
		return errors.New("invalid signed manifest budget")
	}
	if old := q.Previous; old != nil {
		registration, _ := json.Marshal(r)
		a := sequenceLeaseApproval{sha256Hex(registration), q.BootID, r.LeaseKey}
		if _, ok := sequenceLeaseDeadline(a, sequenceLeasePin{}, *old, now); !ok || old.IssuedAt >= q.IssuedAt || old.ExpiresAt >= q.ExpiresAt {
			return errors.New("renewal requires a matching live predecessor and later timestamps")
		}
	}
	var artifact string
	voters := make(map[string]bool)
	for _, e := range m.Owners {
		if !e.Isolated && e.Role == r.LocalRole && e.Path == r.LocalPath && e.Machine == r.LocalMachine {
			artifact = e.ArtifactSHA256
		}
		if !e.Isolated && (e.Role == "current" || e.Role == "promotable") && e.NodeKeySHA256 != "" {
			if !sequenceDigest(e.NodeKeySHA256) || voters[e.Path] {
				return errors.New("invalid or repeated voter")
			}
			voters[e.Path] = true
		}
	}
	if !sequenceCoverage(sequenceReviewFence(r), m, artifact) || len(m.Bindings) == 0 {
		return errors.New("complete inventory, enforcement evidence and authorized bindings required")
	}
	authors := make(map[[3]string]string)
	executors := make(map[string]string)
	seen := make(map[string]bool)
	for _, item := range m.Bindings {
		b := item.Binding
		selector := b.Selector()
		if checkSequenceAuthor(b) != nil || bytes.Equal(b.Author, reviewer) || bytes.Equal(b.Author, r.Verifier) || bytes.Equal(b.Author, r.LeaseKey) || !ed25519.Verify(b.Author, []byte(selector), item.Signature) {
			return errors.New("independent signed author binding required")
		}
		lineage := [3]string{b.Subject, b.Client, b.Connection}
		if seen[selector] || (authors[lineage] != "" && authors[lineage] != string(b.Author)) || (executors[b.Target] != "" && executors[b.Target] != b.Machine) {
			return errors.New("duplicate or conflicting author binding")
		}
		seen[selector], authors[lineage], executors[b.Target] = true, string(b.Author), b.Machine
	}
	return nil
}

// ApproveSequenceRequest requires the reviewer's independent proposal and an
// explicit commitment to the exact bytes examined under the restore fence.
func ApproveSequenceRequest(request, proposal, seed, digest string) ([]byte, error) {
	raw, err := sequenceInput(request, authorityHandoffBudget, false)
	if err != nil {
		return nil, err
	}
	if sha256Hex(raw) != digest {
		return nil, errors.New("explicit approval must match the reviewed request SHA-256")
	}
	var q sequenceRequest
	if err := decodeSequenceProposal(raw, &q); err != nil {
		return nil, err
	}
	canonical, _ := json.Marshal(q)
	if !bytes.Equal(canonical, raw) {
		return nil, errors.New("expected exact unmodified collect output")
	}
	var expected sequenceProposal
	if err := readSequenceProposal(proposal, &expected); err != nil {
		return nil, err
	}
	r := q.Registration
	actual := sequenceProposal{LocalRole: r.LocalRole, LocalPath: r.LocalPath, Verifier: r.Verifier, LeaseKey: r.LeaseKey,
		MaxManifestBytes: r.MaxManifestBytes, Inventory: r.Inventory, Manifest: q.Manifest}
	if !reflect.DeepEqual(expected, actual) {
		return nil, errors.New("request differs from independent inventory, evidence, keys or grants")
	}
	key, err := sequenceReviewKey()
	if err != nil {
		return nil, err
	}
	if err := checkSequenceProposal(q, key, time.Now()); err != nil {
		return nil, err
	}
	sig, err := sequenceSign(seed, key, append([]byte(sequenceReviewPrefix), raw...))
	if err != nil {
		return nil, err
	}
	if _, err := loadReviewedSequence(sequenceEnvelope{Request: raw, Approval: sig}); err != nil {
		return nil, err
	}
	return sig, nil
}
