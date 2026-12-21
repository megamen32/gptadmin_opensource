package authority

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
)

// Only canonical, owner-signed records cross the service. Never serialize
// local state, identities, anchors, or a caller-supplied opaque file.
const V06SyncBundleLimit = maxStateBytes
const syncPageSize = 4
const V06SyncMaxPages = maxSubjects / syncPageSize

type V06SyncDigest struct {
	Version uint64 `json:"version"`
	Digest  string `json:"sha256"`
}

type V06SyncQuery struct {
	Recipient string                   `json:"recipient"`
	Known     map[string]V06SyncDigest `json:"known"`
	After     string                   `json:"after"`
}

type V06SyncPage struct {
	Recipient string   `json:"recipient"`
	Records   [][]byte `json:"records"`
	More      bool     `json:"more"`
}

func ValidSyncRecipient(recipient string) bool { return validID(recipient) }

func syncDigest(r originalenvelope.Rights) (V06SyncDigest, error) {
	b, err := originalenvelope.RightsSigningBytes(r)
	if err != nil {
		return V06SyncDigest{}, err
	}
	h := sha256.Sum256(b)
	return V06SyncDigest{Version: r.Version, Digest: hex.EncodeToString(h[:])}, nil
}

func (s *V06RightsStore) SyncQuery() (V06SyncQuery, error) {
	q := V06SyncQuery{Recipient: s.anchor.Executor, Known: make(map[string]V06SyncDigest)}
	err := s.files.withLock(func() error {
		state, err := s.readLocked()
		if err != nil {
			return err
		}
		for subject, installed := range state.Rights {
			d, err := syncDigest(installed.Record)
			if err != nil {
				return err
			}
			q.Known[subject] = d
		}
		return nil
	})
	return q, err
}

func syncHex(v string) bool {
	if len(v) != 64 {
		return false
	}
	var b [32]byte
	_, err := hex.Decode(b[:], []byte(v))
	return err == nil && hex.EncodeToString(b[:]) == v && b != [32]byte{}
}

// recipient comes from the local peer pin, never the request. A publisher
// can stage decisions for another executor under the same owner and domain.
func (s *V06RightsStore) SyncPage(recipient string, q V06SyncQuery, bundle []json.RawMessage) (V06SyncPage, error) {
	var denied V06SyncPage
	if !validID(recipient) || q.Recipient != recipient || q.Known == nil || len(q.Known) > maxSubjects ||
		len(bundle) > maxSubjects || q.After != "" && !syncHex(q.After) {
		return denied, ErrDenied
	}
	for subject, d := range q.Known {
		if !syncHex(subject) || !syncHex(d.Digest) || d.Version == 0 {
			return denied, ErrDenied
		}
	}
	anchor := s.anchor
	anchor.Executor = recipient
	changed := make(map[string][]byte)
	seen := make(map[string]bool)
	var keys []string
	for _, raw := range bundle {
		r, err := decodeSignedRights(raw, anchor)
		if err != nil {
			return denied, err
		}
		key := subjectIndex(r.Record.Subject)
		if seen[key] {
			return denied, ErrConflict
		}
		seen[key] = true
		d, err := syncDigest(r.Record)
		if err != nil {
			return denied, err
		}
		// Return equal-version divergence as signed evidence. A digest alone
		// must never let a peer poison the recipient's conflict fence.
		if known := q.Known[key]; key <= q.After || known.Version > d.Version || known == d {
			continue
		}
		changed[key], err = json.Marshal(r)
		if err != nil {
			return denied, err
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	p := V06SyncPage{Recipient: recipient, Records: make([][]byte, 0, syncPageSize), More: len(keys) > syncPageSize}
	for _, key := range keys[:min(len(keys), syncPageSize)] {
		p.Records = append(p.Records, changed[key])
	}
	return p, nil
}

// Apply rechecks the live version under the commit fence even if another
// source or an operator changed the store while this page was in flight.
func (s *V06RightsStore) ApplySyncPage(q V06SyncQuery, p V06SyncPage) (string, error) {
	if p.Recipient != s.anchor.Executor || q.Recipient != p.Recipient || p.Records == nil || len(p.Records) > syncPageSize || p.More && len(p.Records) != syncPageSize {
		return "", ErrDenied
	}
	after := q.After
	var records []originalenvelope.SignedRights
	for _, raw := range p.Records {
		r, err := decodeSignedRights(raw, s.anchor)
		if err != nil {
			return "", err
		}
		key := subjectIndex(r.Record.Subject)
		d, err := syncDigest(r.Record)
		if known := q.Known[key]; err != nil || key <= after || known.Version > d.Version || known == d {
			return "", ErrDenied
		}
		after = key
		records = append(records, r)
	}
	var result error
	for _, r := range records {
		if err := s.Apply(s.anchor.Executor, r); err != nil && !errors.Is(err, ErrStale) {
			result = errors.Join(result, err)
		}
	}
	return after, result
}
