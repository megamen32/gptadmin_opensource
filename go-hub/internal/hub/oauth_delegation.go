package hub

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Browser enrollment retains its existing read-only, identity-pinned ceiling.
func oauthDelegableProfile(p AccessProfile) bool {
	if p.Version < 1 || p.AccessMode != accessModeReadonly || p.ApprovedFleet || p.ReadRoots == nil || len(*p.ReadRoots) == 0 || p.WriteRoots != nil || len(p.TargetIdentities) == 0 {
		return false
	}
	for _, target := range p.AllowedTargets {
		if target != "hub" && p.TargetIdentities[target] == "" {
			return false
		}
	}
	return true
}

// Owner consent may name any existing revision; other enrollment retains its narrower policy.
func oauthOwnerDelegableProfile(p AccessProfile) bool {
	return p.ID != "" && p.Version > 0 && (p.AccessMode == accessModeReadonly || p.AccessMode == accessModeFull)
}

func oauthDelegationPathAllowed(r *http.Request) bool {
	return (r.Method == http.MethodGet && r.URL.Path == "/admin/api/clients") ||
		(r.Method == http.MethodPost && r.URL.Path == "/admin/api/mcp/issue-token") ||
		(r.Method == http.MethodPut && onePathSegmentAfter(r.URL.Path, "/admin/api/client-bindings/")) ||
		(r.Method == http.MethodDelete && r.URL.Path != "/admin/api/clients/revoke-all" && onePathSegmentAfter(r.URL.Path, "/admin/api/clients/"))
}

func oauthOnboardedRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	return claims["oauth_onboarded"] == true && firstString(claims, "jti") == ""
}

// Only an authenticated OAuth access JWT minted after onboarding can exercise
// delegation. Stored metadata and its current profile remain authoritative.
func (s *Server) oauthDelegateLocked(r *http.Request) (string, *oauthDelegation) {
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	id := oauthConnectionID(claims)
	client := s.oauthClients[id]
	current := s.accessProfiles[client.ProfileID]
	if !oauthOnboardedRequest(r) || int64FromAnyValue(claims["exp"]) <= s.now().Unix() || client.Revoked || client.Delegate == nil ||
		client.ProfileID == "" || client.ProfileID != AccessProfileIDFromRequest(r) || !profileAllowsTarget(r, "hub") || !profileAllowsTool(r, "access_clients") ||
		!containsString(current.AllowedTargets, "hub") || !containsString(current.AllowedTools, "access_clients") {
		return "", nil
	}
	return id, client.Delegate
}

func (s *Server) oauthDelegate(r *http.Request) (string, *oauthDelegation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.oauthDelegateLocked(r)
}

func ordinaryConnectionRole(role string) bool { return role == "" || role == "client" }

func (s *Server) approvedOAuthDelegationProfileLocked(grant *oauthDelegation, id string) (AccessProfile, bool) {
	p := s.accessProfiles[id]
	return p, grant != nil && grant.ProfileID == id && grant.ProfileVersion == p.Version && oauthOwnerDelegableProfile(p)
}

func oauthUnrestrictedOwnerProfile(p AccessProfile) bool {
	return oauthOwnerDelegableProfile(p) && p.AccessMode == accessModeFull && p.ApprovalMode != approvalModeReadOnly && containsString(p.AllowedTargets, "*") && containsString(p.AllowedTools, "*") &&
		p.TargetGroup == nil && p.RootTools == nil && len(p.ToolRules) == 0 && len(p.DeniedTools) == 0 && p.ReadRoots == nil && p.WriteRoots == nil && len(p.TargetFolders) == 0
}

func (g *oauthDelegation) allowsOwner(p AccessProfile) bool {
	return g != nil && g.OwnerConsent != "" && ((g.ProfileID == "" && g.ProfileVersion == 0) ||
		(g.ProfileID == p.ID && g.ProfileVersion == p.Version && oauthUnrestrictedOwnerProfile(p)))
}

// Reconnect creates a fresh management profile. Never revive children of a
// superseded consent, even when the owner picks the same ceiling again.
func (record managedMCPToken) currentOwnerConsent(parent oauthClientMetadata, profiles map[string]AccessProfile, now int64) bool {
	manager := profiles[parent.ProfileID]
	return record.ExpiresAt > now && record.Role == "owner" && record.AccessMode == accessModeFull &&
		!parent.Revoked && parent.Onboarded && parent.ProfileID == record.OwnerConsent &&
		parent.Delegate.allowsOwner(profiles[record.ProfileID]) && parent.Delegate.OwnerConsent == record.OwnerConsent &&
		parent.Delegate.ProfileID == record.ProfileID && parent.Delegate.ProfileVersion == record.ProfileVersion &&
		manager.AccessMode == accessModeFull && manager.ApprovalMode != approvalModeReadOnly && containsString(manager.AllowedTargets, "hub") && oauthProfileAllows(manager, "hub", "access_clients")
}

func (record managedMCPToken) matchesDelegatedRevision(profile AccessProfile) bool {
	if record.TokenKind == browserGrepMeshTokenKind {
		return record.Role == "client" && record.AccessMode == accessModeReadonly && record.ProfileID == profile.ID && record.ProfileVersion == profile.Version && oauthDelegableProfile(profile)
	}
	if record.Role == "owner" {
		return record.OwnerDelegate != "" && record.AccessMode == accessModeFull && record.ProfileID == profile.ID && record.ProfileVersion == profile.Version && oauthUnrestrictedOwnerProfile(profile)
	}
	return record.Role == "client" && (record.AccessMode == profile.AccessMode || (record.AccessMode == accessModeReadonly && profile.AccessMode == accessModeFull)) && record.ProfileID == profile.ID && record.ProfileVersion == profile.Version && oauthOwnerDelegableProfile(profile)
}

var errOAuthDelegatedIssue = errors.New("issuance requires a new connection ID and the current owner-approved profile revision")

func (s *Server) adminOAuthDelegateIssue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID   string          `json:"client_id"`
		ProfileID  string          `json:"profile_id"`
		TTLDays    int             `json:"ttl_days"`
		Role       json.RawMessage `json:"role"`
		AccessMode string          `json:"access_mode"`
	}
	if err := readBoundedJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	owner := string(req.Role) == `"owner"`
	if (req.Role != nil && !owner) || (req.AccessMode != "" && req.AccessMode != accessModeReadonly && req.AccessMode != accessModeFull) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "invalid delegated role or mode"})
		return
	}
	if req.TTLDays == 0 {
		req.TTLDays = defaultManagedMCPTokenTTLDays
	}
	if req.TTLDays < 1 || req.TTLDays > 3650 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "ttl_days must be between 1 and 3650"})
		return
	}
	id := strings.TrimSpace(req.ClientID)
	if id == "" || len(id) > accessProfileMaxStringBytes || strings.ContainsAny(id, "/\\\x00\r\n") || strings.HasPrefix(id, "gptadmin-") || id == "legacy-ctl" {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": errOAuthDelegatedIssue.Error()})
		return
	}
	token, record, err := s.issueOAuthDelegatedToken(r, id, req.ProfileID, req.AccessMode, req.TTLDays, owner)
	if errors.Is(err, errOAuthDelegatedIssue) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": errOAuthDelegatedIssue.Error()})
	} else if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "connection credential could not be saved"})
	} else {
		writeManagedMCPTokenIssued(w, token, record, req.TTLDays)
	}
}

func (s *Server) issueOAuthDelegatedToken(r *http.Request, clientID, profileID, requestedMode string, ttlDays int, owner bool) (string, managedMCPToken, error) {
	// Retain the same lock order as profile writes. Hold the profile and OAuth
	// store locks through token persistence so another Hub cannot advance the
	// approved revision or revoke the caller between the check and commit.
	accessProfilesProcessMu.Lock()
	defer accessProfilesProcessMu.Unlock()
	s.mu.Lock()
	profilesPath := s.accessProfilesStatePath()
	s.mu.Unlock()
	if profilesPath != "" {
		lock, err := acquireAccessProfilesFileLock(profilesPath)
		if err != nil {
			return "", managedMCPToken{}, err
		}
		defer ReleaseUpdateLock(lock)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accessProfilesStatePath() != profilesPath {
		return "", managedMCPToken{}, errAccessStateConflict
	}
	var token string
	var record managedMCPToken
	issue := func() error {
		if err := s.refreshAccessStateLocked(); err != nil {
			return err
		}
		actor, grant := s.oauthDelegateLocked(r)
		profile, allowed := s.approvedOAuthDelegationProfileLocked(grant, profileID)
		role := "client"
		if owner {
			allowed = grant.allowsOwner(profile) && grant.ProfileID == profileID && grant.OwnerConsent == s.oauthClients[actor].ProfileID && requestAccessMode(r) == accessModeFull
			role = "owner"
			if profileID == "" {
				profile = AccessProfile{AccessMode: accessModeFull}
			}
		}
		if !allowed || clientID == actor || (requestedMode != "" && requestedMode != profile.AccessMode) {
			return errOAuthDelegatedIssue
		}
		if _, registered := s.oauthClients[clientID]; registered {
			return errOAuthDelegatedIssue
		}
		unused := func(latest map[string]managedMCPToken) error {
			for id, existing := range latest {
				if id == clientID || existing.ClientID == clientID {
					return errOAuthDelegatedIssue
				}
			}
			return nil
		}
		if err := unused(s.managedMCP); err != nil {
			return err
		}
		var err error
		token, record, err = newManagedMCPToken(clientID, ttlDays, s.origin(r), s.resource(r), profile.AccessMode, profile.ID, role, s.now().Unix())
		if err != nil {
			return err
		}
		record.ProfileVersion = profile.Version
		if owner {
			record.OwnerDelegate, record.OwnerConsent = actor, grant.OwnerConsent
		}
		s.managedMCP[record.ID] = record
		return s.saveManagedMCPStateCheckedLocked(unused)
	}
	var err error
	if path := s.oauthClientsStatePath(); path != "" {
		err = withAccessStateLock(path, issue)
	} else {
		err = issue()
	}
	return token, record, err
}

func (s *Server) delegatedTargetAllowedLocked(actor, id string) bool {
	if actor == id || strings.ContainsAny(id, "/\\") {
		return false
	}
	if record, ok := s.managedMCP[id]; ok {
		if record.TokenKind != "durable" || record.BootstrapDigest != "" || record.ClientID == actor || !ordinaryConnectionRole(record.Role) || record.RevokedAt != 0 {
			return false
		}
		client := s.oauthClients[record.ClientID]
		return client.Delegate == nil && ordinaryConnectionRole(client.Role)
	}
	client, ok := s.oauthClients[id]
	if !ok || client.FirstGrant || client.Revoked || client.Delegate != nil || !ordinaryConnectionRole(client.Role) {
		return false
	}
	for _, token := range s.managedMCP {
		if token.ClientID == id && token.RevokedAt == 0 && !ordinaryConnectionRole(token.Role) {
			return false
		}
	}
	return true
}

func (s *Server) mutateDelegatedConnection(r *http.Request, id, profileID string, revoke bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	actor, grant := s.oauthDelegateLocked(r)
	if grant == nil || !s.delegatedTargetAllowedLocked(actor, id) {
		return http.StatusForbidden, nil
	}
	if !revoke {
		if _, ok := s.approvedOAuthDelegationProfileLocked(grant, profileID); !ok {
			return http.StatusForbidden, nil
		}
	}
	if record, ok := s.managedMCP[id]; ok {
		if revoke {
			record.RevokedAt = s.now().Unix()
		} else {
			record.ProfileID = profileID
			if record.ProfileVersion != 0 {
				record.ProfileVersion = grant.ProfileVersion
			}
		}
		s.managedMCP[id] = record
		return http.StatusOK, s.saveManagedMCPStateLocked()
	}
	client := s.oauthClients[id]
	if revoke {
		client.Revoked = true
	} else {
		client.ProfileID = profileID
	}
	s.oauthClients[id] = client
	return http.StatusOK, s.saveOAuthClientsStateLocked()
}

func (s *Server) writeDelegatedConnectionChange(w http.ResponseWriter, r *http.Request, id, profileID string, revoke bool) {
	status, err := s.mutateDelegatedConnection(r, id, profileID, revoke)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "connection change could not be saved"})
	} else if status != http.StatusOK {
		writeJSON(w, status, map[string]any{"detail": "connection or permission is outside the owner-approved delegation"})
	} else {
		writeJSON(w, status, map[string]any{"ok": true, "id": id, "profile_id": profileID, "revoked": revoke})
	}
}
