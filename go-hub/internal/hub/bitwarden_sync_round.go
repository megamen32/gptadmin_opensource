package hub

import (
	"context"
	"crypto/rand"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/bitwarden"
)

// One round of the Bitwarden sync. It reads the store, reads Bitwarden, plans
// with the pure functions, pushes passwords one by one, and then changes the
// store in one save. The store lock is never held during HTTP.

// bitwardenSnapshot is the store as the round read it: the records, and the
// decrypted value of each shared remembered record.
type bitwardenSnapshot struct {
	requests map[string]persistedSecretRequest
	values   map[string]string
}

func (s *Server) bitwardenSnapshot() bitwardenSnapshot {
	st := s.secretStore
	st.mu.Lock()
	defer st.mu.Unlock()
	snap := bitwardenSnapshot{requests: make(map[string]persistedSecretRequest, len(st.requests)), values: map[string]string{}}
	for ref, r := range st.requests {
		snap.requests[ref] = r
		if r.OwnerFingerprint == sharedVault && readyRemembered(r) {
			if v, err := st.decryptRecord(ref); err == nil {
				snap.values[ref] = v
			}
		}
	}
	return snap
}

// bitwardenRoundOnce returns the counts of the changes it made, or an error
// that changed nothing in the store.
func (s *Server) bitwardenRoundOnce(ctx context.Context, now time.Time) (map[string]int, error) {
	if s.secretStoreErr != nil || s.secretStore == nil {
		return nil, errors.New("the secret store is unavailable")
	}
	raw, err := s.secretStore.systemValue(s.cfg.BitwardenSecretRef)
	if err != nil {
		return nil, errBitwardenAccess
	}
	acc, err := parseAccess(raw)
	if err != nil {
		return nil, err
	}
	key := syncKey(acc.ClientSecret)
	c := s.bitwardenClient()
	b := s.bitwarden
	snap := s.bitwardenSnapshot()

	var rev int64
	err = s.bitwardenCall(ctx, c, acc, func(tok bitwarden.Token) error {
		var callErr error
		rev, callErr = c.RevisionDate(ctx, tok)
		return callErr
	})
	if err != nil {
		return nil, err
	}
	state := fullSyncState{
		Now:            now,
		LastFull:       b.lastFull,
		LastRevision:   b.lastRevision,
		Revision:       rev,
		LocalChanged:   localValuesChanged(key, snap.requests, snap.values),
		MissingPending: len(b.missing) > 0,
	}
	if !needFullSync(state) {
		return nil, nil
	}
	changes, err := s.bitwardenFullRound(ctx, c, acc, key, snap, now)
	if err != nil {
		return nil, err
	}
	b.lastFull, b.lastRevision = now, rev
	return changes, nil
}

// bitwardenFullRound reads every login, plans, pushes and commits.
func (s *Server) bitwardenFullRound(ctx context.Context, c bitwarden.Client, acc bitwardenAccess, key []byte, snap bitwardenSnapshot, now time.Time) (map[string]int, error) {
	b := s.bitwarden
	var body []byte
	err := s.bitwardenCall(ctx, c, acc, func(tok bitwarden.Token) error {
		var callErr error
		body, callErr = c.Sync(ctx, tok)
		return callErr
	})
	if err != nil {
		return nil, err
	}
	vault, err := bitwarden.OpenVault(body, acc.Email, acc.Password)
	if err != nil {
		return nil, err
	}
	remote := make([]bitwarden.Secret, 0, len(vault.Logins))
	for _, l := range vault.Logins {
		remote = append(remote, bitwarden.ToSecret(l))
	}
	adopt := adoptions(key, snap.requests, snap.values, remote)
	linked, _ := applyAdoptions(snap.requests, adopt)
	unique := bitwarden.UniqueNames(remote, takenNames(linked))
	local := localSecretsOf(linked, snap.values)
	last := lastCopied(linked, b.missing)
	actions, err := bitwarden.Plan(key, last, unique, vault.Unreadable, local)
	if err != nil {
		return nil, err
	}
	pushes := s.pushPlanned(ctx, c, acc, vault, actions, last, key, now)
	changes, err := s.commitBitwardenRound(key, adopt, actions, linked, pushes, now)
	if err != nil {
		return nil, err
	}
	b.missing = nextMissing(b.missing, actions)
	return changes, nil
}

// pushPlanned sends each planned password to Bitwarden, one item at a time.
func (s *Server) pushPlanned(ctx context.Context, c bitwarden.Client, acc bitwardenAccess, vault bitwarden.Vault,
	actions []bitwarden.Action, last map[string]bitwarden.Copied, key []byte, now time.Time) map[string]pushResult {
	out := map[string]pushResult{}
	for _, a := range actions {
		if a.Kind == bitwarden.ActionPushOut {
			out[a.External] = s.pushOne(ctx, c, acc, vault, a, last[a.External].ValueHash, key, now)
		}
	}
	return out
}

// pushOne writes the local password into the item. The item must still hold
// the password that both sides agreed on, and the write is checked by a read.
func (s *Server) pushOne(ctx context.Context, c bitwarden.Client, acc bitwardenAccess, vault bitwarden.Vault,
	a bitwarden.Action, agreed string, key []byte, now time.Time) pushResult {
	id := strings.TrimPrefix(a.External, "bitwarden:")
	itemKey, err := vault.ItemKey(id)
	if err != nil {
		return pushResult{Problem: pushFailedText}
	}
	var cipher []byte
	err = s.bitwardenCall(ctx, c, acc, func(tok bitwarden.Token) error {
		var callErr error
		cipher, callErr = c.GetCipher(ctx, tok, id)
		return callErr
	})
	if err != nil {
		return pushResult{Problem: pushFailedText}
	}
	current, err := bitwarden.CipherPassword(cipher, itemKey)
	if err != nil {
		return pushResult{Problem: pushFailedText}
	}
	if bitwarden.ValueHash(key, current) != agreed {
		return pushResult{Problem: conflictText}
	}
	next, err := bitwarden.WithPassword(cipher, itemKey, a.Local.Value, now, rand.Reader)
	if err != nil {
		return pushResult{Problem: pushFailedText}
	}
	err = s.bitwardenCall(ctx, c, acc, func(tok bitwarden.Token) error {
		return c.PutCipher(ctx, tok, id, next)
	})
	if err != nil {
		return pushResult{Problem: pushFailedText}
	}
	var after []byte
	err = s.bitwardenCall(ctx, c, acc, func(tok bitwarden.Token) error {
		var callErr error
		after, callErr = c.GetCipher(ctx, tok, id)
		return callErr
	})
	if err != nil {
		return pushResult{Problem: pushFailedText}
	}
	if written, err := bitwarden.CipherPassword(after, itemKey); err != nil || written != a.Local.Value {
		return pushResult{Problem: pushFailedText}
	}
	return pushResult{Hash: bitwarden.ValueHash(key, a.Local.Value)}
}

// commitBitwardenRound applies the plan under the store lock. Records that
// changed since the plan are left for the next round.
func (s *Server) commitBitwardenRound(key []byte, adopt []adoption, actions []bitwarden.Action,
	planned map[string]persistedSecretRequest, pushes map[string]pushResult, now time.Time) (map[string]int, error) {
	var freshErr error
	fresh := func() string {
		v, err := randomSecretString(18)
		if err != nil && freshErr == nil {
			freshErr = err
		}
		return v
	}
	st := s.secretStore
	st.mu.Lock()
	defer st.mu.Unlock()
	current, adopted := applyAdoptions(st.requests, adopt)
	kept := stillPlanned(current, actions, planRefs(planned))
	res := applyPlan(current, kept, applyInput{Key: key, Now: now.UnixNano(), Fresh: fresh, Pushed: pushes})
	if freshErr != nil {
		return nil, freshErr
	}
	if adopted > 0 {
		res.Counts["adopt"] = adopted
	}
	if reflect.DeepEqual(res.Requests, st.requests) {
		return nil, nil
	}
	written := []string{}
	for _, w := range res.Writes {
		if err := st.writeEncryptedRecord(w.Ref, []byte(w.Value)); err != nil {
			st.removeWrittenLocked(written)
			return nil, err
		}
		written = append(written, w.Ref)
	}
	previous := st.requests
	st.requests = res.Requests
	if err := st.saveStateLocked(); err != nil {
		st.requests = previous
		st.removeWrittenLocked(written)
		return nil, err
	}
	st.removeRetiredRecordsLocked(previous)
	return res.Counts, nil
}
