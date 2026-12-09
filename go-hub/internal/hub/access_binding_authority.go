package hub

import "net/http"

// Binding commits fence the caller as well as the target: another Hub can
// revoke or demote an owner after authentication but before the write.
type bindingOwner struct {
	kind     string
	id       string
	revision uint64
	expires  int64
}

func (s *Server) bindingOwnerLocked(r *http.Request, control bool) bindingOwner {
	if control {
		return bindingOwner{kind: "control"}
	}
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	owner := bindingOwner{expires: int64FromAnyValue(claims["exp"])}
	if record, ok := s.managedMCP[firstString(claims, "jti")]; ok {
		owner.kind, owner.id, owner.revision = "managed", record.ID, record.BindingRevision
	} else if id := firstString(claims, "client_id"); id != "" {
		owner.kind, owner.id, owner.revision = "oauth", id, s.oauthClients[id].BindingRevision
	}
	return owner
}

func (s *Server) validManagedBindingOwner(owner bindingOwner, records map[string]managedMCPToken) bool {
	if owner.kind != "managed" {
		return true
	}
	record, ok := records[owner.id]
	return ok && record.BindingRevision == owner.revision && record.Role == "owner" && record.RevokedAt == 0 && (record.ExpiresAt == 0 || record.ExpiresAt > s.now().Unix()) && owner.expires > s.now().Unix()
}

func (s *Server) validOAuthBindingOwner(owner bindingOwner, records map[string]oauthClientMetadata) bool {
	if owner.kind != "oauth" {
		return true
	}
	client, ok := records[owner.id]
	return ok && client.BindingRevision == owner.revision && client.Role == "owner" && !client.Revoked && !client.Onboarded && owner.expires > s.now().Unix()
}

func (s *Server) withBindingOwnerFenceLocked(owner bindingOwner, targetKind string, save func() error) error {
	if owner.kind == "control" || owner.kind == targetKind {
		return save()
	}
	if owner.kind == "managed" {
		path := s.managedMCPStatePath()
		if path == "" {
			if !s.validManagedBindingOwner(owner, s.managedMCP) {
				return errAccessStateConflict
			}
			return save()
		}
		return withAccessStateLock(path, func() error {
			var state managedMCPTokenState
			if err := readAccessStateJSON(path, 8<<20, &state); err != nil {
				return err
			}
			if !s.validManagedBindingOwner(owner, state.Tokens) {
				return errAccessStateConflict
			}
			return save()
		})
	}
	if owner.kind == "oauth" {
		path := s.oauthClientsStatePath()
		if path == "" {
			if !s.validOAuthBindingOwner(owner, s.oauthClients) {
				return errAccessStateConflict
			}
			return save()
		}
		return withAccessStateLock(path, func() error {
			var state oauthClientsState
			if err := readAccessStateJSON(path, oauthClientsStateMaxBytes, &state); err != nil {
				return err
			}
			if !s.validOAuthBindingOwner(owner, state.Clients) {
				return errAccessStateConflict
			}
			return save()
		})
	}
	return errAccessStateConflict
}
