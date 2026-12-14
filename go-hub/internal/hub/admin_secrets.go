package hub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Legacy owner fingerprints are hex digests. These disjoint namespaces live
// in this installation's existing encrypted store and survive snapshot transfer.
const sharedVault = "vault:shared"
const profileVault = "vault:profile:"
const setVault = "vault:sets:"

func secretOwners(r *http.Request, legacy string) []string {
	owners := []string{legacy}
	id := AccessProfileIDFromRequest(r)
	if legacy == "" || id == "" || requestAccessMode(r) != accessModeFull || authorizeToolAction(r, "hub", "secret_status", nil) != nil {
		return owners
	}
	p, _ := AccessProfileFromRequest(r)
	switch p.secretSet {
	case "":
		return append(owners, profileVault+id, sharedVault) // existing connections retain their previous scope
	case "none":
		return owners
	case "shared":
		return append(owners, sharedVault)
	default:
		return append(owners, p.secretSet)
	}
}

// Set IDs are generated, immutable and never recycled. A deleted set loses
// even shared access. Owner matches managed namespaces only, never legacy IDs.
func visibleNamespace(owners []string, sets map[string]string, ns string) bool {
	if len(owners) != 2 || owners[1] == sharedVault {
		return containsString(owners, ns)
	}
	set := owners[1]
	if ns == owners[0] || set == "owner" && adminSecretOwner(ns) {
		return true
	}
	return sets[set] != "" && (ns == sharedVault || strings.HasPrefix(ns, setVault) && containsString(strings.Split(strings.TrimPrefix(ns, setVault), ","), set))
}

func (s *SecretStore) findVisible(owners []string, q SecretQuery) []SecretMeta {
	out := []SecretMeta{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.requests {
		if v.Remember && v.Status == "ready" && visibleNamespace(owners, s.sets, v.OwnerFingerprint) && secretMatches(v, q) {
			out = append(out, secretMetaFromPersisted(v))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		x, y := s.requests[a.Ref].OwnerFingerprint, s.requests[b.Ref].OwnerFingerprint
		if x != y {
			if x == owners[0] || y == sharedVault {
				return true
			}
			if y == owners[0] || x == sharedVault {
				return false
			}
			return x < y
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.After(b.CreatedAt)
		}
		return a.Ref < b.Ref
	})
	return out
}

func (s *SecretStore) visibleOwner(ref string, owners []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if record, ok := s.requests[ref]; ok && visibleNamespace(owners, s.sets, record.OwnerFingerprint) {
		return record.OwnerFingerprint
	}
	return ""
}

func (s *SecretStore) resolveVisible(key string, owners []string, uses *vaultUses) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", ErrSecretNotFound
	}
	if owner := s.visibleOwner(key, owners); owner != "" {
		return s.resolveUsed(key, owner, uses)
	}
	// Preserve private names first, then the effective profile, then shared.
	if found := s.findVisible(owners, SecretQuery{Name: key}); len(found) > 0 {
		ref := found[0].Ref
		return s.resolveUsed(ref, s.visibleOwner(ref, owners), uses)
	}
	return "", ErrSecretNotFound
}

type vaultAction struct {
	Password, Code string
	Assertion json.RawMessage `json:"assertion"`
	Sets                                                 []string `json:"sets"`
	ConnectionID                                         string   `json:"connection_id"`
	SecretSet                                            string   `json:"secret_set"`
	InstructionSet                                       string   `json:"instruction_set"`
	Revision                                             *uint64  `json:"binding_revision"`
	Action, Name, Scope, Account, Ref, Value, Visibility string
	ProfileID                                            string `json:"profile_id"`
	Confirm                                              bool
}
type adminSecretMeta struct {
	Sets []string `json:"sets,omitempty"`
	SecretMeta
	Visibility string `json:"visibility"`
	ProfileID  string `json:"profile_id,omitempty"`
}

func adminSecretOwner(owner string) bool {
	return owner == sharedVault || strings.HasPrefix(owner, profileVault) && len(owner) > len(profileVault) || strings.HasPrefix(owner, setVault)
}

func (s *SecretStore) adminSecretList() []adminSecretMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := []adminSecretMeta{}
	for _, record := range s.requests {
		if !record.Remember || record.Status != "ready" || !adminSecretOwner(record.OwnerFingerprint) {
			continue
		}
		item := adminSecretMeta{SecretMeta: secretMetaFromPersisted(record), Visibility: "shared"}
		if strings.HasPrefix(record.OwnerFingerprint, setVault) {
			item.Visibility = "sets"
			item.Sets = strings.Split(strings.TrimPrefix(record.OwnerFingerprint, setVault), ",")
		} else if record.OwnerFingerprint != sharedVault {
			item.Visibility = "profile"
			item.ProfileID = strings.TrimPrefix(record.OwnerFingerprint, profileVault)
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.After(items[j].CreatedAt) })
	return items
}

func (s *Server) adminSecrets(w http.ResponseWriter, r *http.Request) {
	setSecretIngressHeaders(w)
	deny := func(code int) { writeJSON(w, code, map[string]any{"detail": "vault request rejected"}) }
	if r.Method != http.MethodPost {
		deny(405)
		return
	}
	if !s.authenticatedAdminCookie(r) || !s.adminSessionValid(r) || r.Header.Get("Authorization") != "" || r.Header.Get("Origin") == "" || !sameOriginAdminMutation(r, adminRequestOrigin(r)) {
		deny(403)
		return
	}
	if s.secretStore == nil || s.secretStoreErr != nil || s.effectiveAuthMode() == "reader" {
		deny(503)
		return
	}
	var in vaultAction
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, secretIngressMaxBodyBytes))
	d.DisallowUnknownFields()
	if strings.Split(r.Header.Get("Content-Type"), ";")[0] != "application/json" || d.Decode(&in) != nil || d.Decode(&struct{}{}) != io.EOF {
		deny(400)
		return
	}
	result := map[string]any{}
	switch in.Action {
	case "reveal_begin", "reveal":
		s.vaultReveal(w,r,in)
		return
	case "history":
		s.vaultHistory(w, in.Ref)
		return
	case "binding", "bind":
		binding, code := s.vaultConnection(in)
		if code != 200 {
			deny(code)
			return
		}
		writeJSON(w, 200, binding)
		return
	case "create_set", "delete_set":
		if !in.Confirm {
			deny(400)
			return
		}
		id, code := s.secretStore.changeSet(in)
		if code != 200 {
			deny(code)
			return
		}
		result["set_id"] = id
		s.addSecurityAudit("vault_"+in.Action, map[string]any{"set_id": id})
	case "list":
	case "add", "replace", "delete", "update":
		if !in.Confirm {
			deny(400)
			return
		}
		profiles, err := s.accessProfilesSnapshot()
		if err != nil {
			deny(503)
			return
		}
		code := s.secretStore.changeRemembered(in, profiles)
		s.addSecurityAudit("vault_"+in.Action, map[string]any{"status": code})
		if code != 200 {
			deny(code)
			return
		}
	default:
		deny(400)
		return
	}
	result["items"] = s.secretStore.adminSecretList()
	result["sets"] = s.secretStore.setNames()
	writeJSON(w, 200, result)
}

func (s *SecretStore) changeRemembered(in vaultAction, profiles map[string]AccessProfile) int {
	meta := SecretRequestMeta{Name: strings.TrimSpace(in.Name), Account: strings.TrimSpace(in.Account), Scope: strings.Split(in.Scope, ","), Remember: true}
	if in.Action == "update" {
		return s.updateRemembered(in, meta)
	}
	label := meta.Name
	var owner string
	if in.Action == "add" {
		if in.Ref != "" || label == "" || len(meta.Scope) > maxSecretScopeEntries {
			return 400
		}
		switch {
		case in.Visibility == "sets" && len(in.Sets) > 0 && len(in.Sets) <= 128 && in.ProfileID == "":
			sets := s.setNames()
			sort.Strings(in.Sets)
			for i, id := range in.Sets {
				if sets[id] == "" || i > 0 && in.Sets[i-1] == id {
					return 400
				}
			}
			owner = setVault + strings.Join(in.Sets, ",")
		case len(in.Sets) > 0:
			return 400
		case in.Visibility == "shared" && in.ProfileID == "":
			owner = sharedVault
		case in.Visibility == "profile" && in.ProfileID != "" && profiles[in.ProfileID].ID == in.ProfileID:
			owner = profileVault + in.ProfileID
		default:
			return 400
		}
		if len(s.Find(owner, SecretQuery{Name: meta.Name})) != 0 {
			return 409
		}
	} else {
		if in.Visibility != "" || in.ProfileID != "" {
			return 400
		}
		s.mu.Lock()
		old, ok := s.requests[in.Ref]
		s.mu.Unlock()
		owner = old.OwnerFingerprint
		if !ok || !adminSecretOwner(owner) || !old.Remember || old.Status != "ready" {
			return 409
		}
		if in.Action == "delete" {
			_, err := s.forget(in.Ref, owner, true)
			if err != nil {
				return 503
			}
			return 200
		}
		if strings.HasPrefix(owner, profileVault) {
			id := strings.TrimPrefix(owner, profileVault)
			if profiles[id].ID != id {
				return 409
			}
		}
		meta.Name, meta.Scope, meta.Account, label = old.Name, old.Scope, old.Account, old.Label
	}
	if in.Value == "" {
		return 400
	}
	request, token, err := s.createNamedRequest(owner, label, "GPTADMIN_SECRET", time.Minute, false, meta)
	if err != nil {
		return 503
	}
	if _, err = s.consumeRequest(token, in.Value, &in.Ref); err != nil {
		if _, cleanup := s.Forget(request.Ref, owner); cleanup != nil {
			return 503
		}
		if errors.Is(err, ErrSecretRequestConsumed) {
			return 409
		}
		return 503
	}
	return 200
}

func (s *SecretStore) updateRemembered(in vaultAction, meta SecretRequestMeta) int {
	if in.Value != "" || in.ProfileID != "" || in.Ref == "" || meta.Name == "" || len(meta.Scope) > maxSecretScopeEntries {
		return 400
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.requests[in.Ref]
	if !ok || !old.Remember || old.Status != "ready" || !(old.OwnerFingerprint == sharedVault || strings.HasPrefix(old.OwnerFingerprint, setVault)) {
		return 409
	}
	owner := sharedVault
	if in.Visibility == "sets" && len(in.Sets) > 0 && len(in.Sets) <= 128 {
		sort.Strings(in.Sets)
		for i, id := range in.Sets {
			if s.sets[id] == "" || i > 0 && in.Sets[i-1] == id {
				return 400
			}
		}
		owner = setVault + strings.Join(in.Sets, ",")
	} else if in.Visibility != "shared" || len(in.Sets) != 0 {
		return 400
	}
	for ref, record := range s.requests {
		if ref != in.Ref && record.OwnerFingerprint == owner && record.Remember && record.Status == "ready" && strings.EqualFold(record.Name, meta.Name) {
			return 409
		}
	}
	next := old
	next.Name, next.Label, next.Account = meta.Name, meta.Name, meta.Account
	next.Scope, next.OwnerFingerprint = normalizeSecretScopes(meta.Scope), owner
	s.requests[in.Ref] = next
	if err := s.saveStateLocked(); err != nil {
		s.requests[in.Ref] = old
		return 503
	}
	return 200
}
