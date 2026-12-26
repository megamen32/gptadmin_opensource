package hub

import (
	"sort"
	"strings"

	"github.com/megamen32/gptadmin/go-hub/internal/bitwarden"
)

// Pure helpers of the Bitwarden sync. They read the store and the values the
// caller decrypted, and return what to plan. They do no I/O.

// adoption links an unlinked shared secret to a Bitwarden item with the same
// name and password, for example after an older version dropped the link.
type adoption struct {
	Ref       string
	External  string
	Name      string
	ValueHash string
}

// isLinkedCurrent is true for the shared record that holds the current value of
// a synced item.
func isLinkedCurrent(r persistedSecretRequest) bool {
	return r.OwnerFingerprint == sharedVault && r.Status == "ready" && r.External != "" && !r.ExternalOld
}

// localSecretsOf maps each synced item to its GPT Admin copy. values holds the
// decrypted value of each ref; a ref without a value is left out.
func localSecretsOf(requests map[string]persistedSecretRequest, values map[string]string) map[string]bitwarden.LocalSecret {
	out := map[string]bitwarden.LocalSecret{}
	for ref, r := range requests {
		v, ok := values[ref]
		if !isLinkedCurrent(r) || !ok {
			continue
		}
		out[r.External] = bitwarden.LocalSecret{Value: v, Name: r.Name, Account: r.Account, Scope: append([]string(nil), r.Scope...)}
	}
	return out
}

// lastCopied is what each synced item held at the last sync, with the number
// of reads in a row that did not find it.
func lastCopied(requests map[string]persistedSecretRequest, missing map[string]int) map[string]bitwarden.Copied {
	out := map[string]bitwarden.Copied{}
	for _, r := range requests {
		if isLinkedCurrent(r) {
			out[r.External] = bitwarden.Copied{ValueHash: r.ExternalHash, MissingReads: missing[r.External]}
		}
	}
	return out
}

// takenNames are the names of the owner's shared remembered secrets that are
// not synced. A synced name must not clash with them.
func takenNames(requests map[string]persistedSecretRequest) []string {
	out := []string{}
	for _, r := range requests {
		if r.OwnerFingerprint == sharedVault && readyRemembered(r) && r.External == "" {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out
}

// linkedItems is the set of items that already have a record of any kind.
func linkedItems(requests map[string]persistedSecretRequest) map[string]bool {
	out := map[string]bool{}
	for _, r := range requests {
		if r.External != "" {
			out[r.External] = true
		}
	}
	return out
}

// adoptions finds shared unlinked secrets that match a Bitwarden item by name
// and password. A name that two items share is never adopted.
func adoptions(key []byte, requests map[string]persistedSecretRequest, values map[string]string, remote []bitwarden.Secret) []adoption {
	sorted := append([]bitwarden.Secret(nil), remote...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].External < sorted[j].External })
	nameCount := map[string]int{}
	for _, s := range sorted {
		nameCount[strings.ToLower(s.Name)]++
	}
	linked := linkedItems(requests)
	used := map[string]bool{}
	refs := sortedRefs(requests)
	var out []adoption
	for _, s := range sorted {
		if linked[s.External] || nameCount[strings.ToLower(s.Name)] != 1 {
			continue
		}
		for _, ref := range refs {
			r := requests[ref]
			if used[ref] || r.OwnerFingerprint != sharedVault || !readyRemembered(r) || r.External != "" ||
				!strings.EqualFold(r.Name, s.Name) || values[ref] != s.Value {
				continue
			}
			used[ref] = true
			out = append(out, adoption{Ref: ref, External: s.External, Name: r.Name, ValueHash: bitwarden.ValueHash(key, s.Value)})
			break
		}
	}
	return out
}

// applyAdoptions links the adopted records. A record that is already linked, or
// that changed its name meanwhile, is skipped. It returns a new map and the count.
func applyAdoptions(requests map[string]persistedSecretRequest, adopt []adoption) (map[string]persistedSecretRequest, int) {
	out := make(map[string]persistedSecretRequest, len(requests))
	for ref, r := range requests {
		out[ref] = r
	}
	linked := linkedItems(out)
	n := 0
	for _, a := range adopt {
		r, ok := out[a.Ref]
		if !ok || linked[a.External] || r.OwnerFingerprint != sharedVault || !readyRemembered(r) || r.External != "" || !strings.EqualFold(r.Name, a.Name) {
			continue
		}
		r.External, r.ExternalHash = a.External, a.ValueHash
		out[a.Ref] = r
		linked[a.External] = true
		n++
	}
	return out, n
}

// localValuesChanged is true when a synced copy holds a value other than the
// one both sides agreed on.
func localValuesChanged(key []byte, requests map[string]persistedSecretRequest, values map[string]string) bool {
	for ref, r := range requests {
		v, ok := values[ref]
		if isLinkedCurrent(r) && ok && bitwarden.ValueHash(key, v) != r.ExternalHash {
			return true
		}
	}
	return false
}

// planRefs maps each synced item to the ref of its current record.
func planRefs(requests map[string]persistedSecretRequest) map[string]string {
	out := map[string]string{}
	for ref, r := range requests {
		if isLinkedCurrent(r) {
			out[r.External] = ref
		}
	}
	return out
}

// stillPlanned keeps the actions whose item still has the record it had when
// the plan was made. The others are planned again by the next round. A push that
// Bitwarden confirmed is kept also for a newer record that was made from the same
// agreed value: both sides did agree on the pushed password meanwhile.
func stillPlanned(requests map[string]persistedSecretRequest, actions []bitwarden.Action,
	planned map[string]persistedSecretRequest, pushes map[string]pushResult) []bitwarden.Action {
	now, then := planRefs(requests), planRefs(planned)
	out := []bitwarden.Action{}
	for _, a := range actions {
		cur, old := now[a.External], then[a.External]
		confirmed := a.Kind == bitwarden.ActionPushOut && pushes[a.External].Hash != "" && cur != "" && old != "" &&
			requests[cur].ExternalHash == planned[old].ExternalHash
		if a.External == "" || cur == old || confirmed {
			out = append(out, a)
		}
	}
	return out
}

// nextMissing counts the items that a read did not find. An item found again,
// or forgotten, is no longer counted.
func nextMissing(missing map[string]int, actions []bitwarden.Action) map[string]int {
	out := make(map[string]int, len(missing))
	for ext, n := range missing {
		out[ext] = n
	}
	for _, a := range actions {
		if a.Kind == bitwarden.ActionMissing {
			out[a.External] = 1
		} else {
			delete(out, a.External)
		}
	}
	return out
}
