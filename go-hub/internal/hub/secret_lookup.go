package hub

import (
	"sort"
	"strings"
)

// currentOnlyCandidates keeps the records that a scope lookup may answer with.
// NAME.new and NAME.old are replacement and previous values of NAME; when NAME
// itself is among the records of the same owner they are not candidates. Other
// records are kept as they are, and so are NAME.new and NAME.old without NAME.
func currentOnlyCandidates(found []persistedSecretRequest) []persistedSecretRequest {
	named := map[string]bool{}
	for _, record := range found {
		if name := lowerName(record.Name); name != "" {
			named[record.OwnerFingerprint+"\x00"+name] = true
		}
	}
	out := make([]persistedSecretRequest, 0, len(found))
	for _, record := range found {
		if base, ok := replacementBaseName(lowerName(record.Name)); ok && named[record.OwnerFingerprint+"\x00"+base] {
			continue
		}
		out = append(out, record)
	}
	return out
}

func lowerName(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// replacementBaseName returns NAME for NAME.new or NAME.old.
func replacementBaseName(name string) (string, bool) {
	for _, suffix := range []string{replacementSecretSuffix, previousSecretSuffix} {
		if base, ok := strings.CutSuffix(name, suffix); ok && base != "" {
			return base, true
		}
	}
	return "", false
}

// findVisibleRecords lists the ready remembered records the owners may see and
// that match q, in the order the callers expect: the owner's own first.
func (s *SecretStore) findVisibleRecords(owners []string, q SecretQuery) []persistedSecretRequest {
	out := []persistedSecretRequest{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.requests {
		if v.Remember && v.Status == "ready" && visibleNamespace(owners, s.sets, v.OwnerFingerprint) && secretMatches(v, q) {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return secretPrecedes(out[i], out[j], owners[0]) })
	return out
}

// secretPrecedes orders records of the same name: the caller's own first, then
// set and profile secrets, then shared ones, decoys last; newer first within one namespace.
func secretPrecedes(a, b persistedSecretRequest, owner string) bool {
	if a.OwnerFingerprint != b.OwnerFingerprint {
		if a.OwnerFingerprint == decoyVault || b.OwnerFingerprint == decoyVault {
			return b.OwnerFingerprint == decoyVault // a real secret of the same name always wins
		}
		if a.OwnerFingerprint == owner || b.OwnerFingerprint == sharedVault {
			return true
		}
		if b.OwnerFingerprint == owner || a.OwnerFingerprint == sharedVault {
			return false
		}
		return a.OwnerFingerprint < b.OwnerFingerprint
	}
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt > b.CreatedAt
	}
	return a.Ref < b.Ref
}
