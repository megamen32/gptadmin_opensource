package hub

import (
	"errors"
	"net/http"
	"path/filepath"
	"slices"
)

// restoreOriginalOAuthRegistration imports only the exact pre-continuity
// registration; tokens and profiles are never inferred or overwritten.
func (s *Server) restoreOriginalOAuthRegistration(clientID, redirect string) error {
	return s.checkOriginalRegistration(clientID, redirect, true)
}

func (s *Server) checkOriginalRegistration(clientID, redirect string, commit bool) error {
	if !s.authContinuityEnabled() || s.cfg.ConfigDir == "" {
		return errors.New("no independent registration archive")
	}
	path := filepath.Join(s.cfg.ConfigDir, oauthClientsStateFilename)
	if err := regularAuthPath(path, false); err != nil {
		return errors.New("registration archive unavailable")
	}
	var legacy oauthClientsState
	if err := readAccessStateJSON(path, oauthClientsStateMaxBytes, &legacy); err != nil {
		return err
	}
	record, ok := legacy.Clients[clientID]
	if !ok || record.Revoked || record.FirstGrant || record.RegistrationID != "" || validateOAuthClientMetadata(clientID, record) != nil || !slices.Contains(record.RedirectURIs, redirect) {
		return errors.New("original registration and callback do not match")
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	accessProfilesProcessMu.Lock()
	defer accessProfilesProcessMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.authWriteErrorLocked(); err != nil {
		return err
	}
	if !s.authInitialized || s.authState.Pending {
		return errors.New("authority unavailable")
	}
	bundle, err := s.readAuthSlot(s.authState)
	if err != nil {
		return err
	}
	if _, exists := bundle.Clients.Clients[clientID]; exists {
		return errors.New("registration already exists")
	}
	if len(bundle.Clients.Clients) >= oauthClientsMaxItems {
		return errors.New("registration limit reached")
	}
	profiles, err := s.readControlProfiles(s.accessProfilesStatePath())
	if err != nil {
		return err
	}
	if record.ProfileID != "" && profiles[record.ProfileID].ID != record.ProfileID {
		return errors.New("original access profile unavailable")
	}
	if bundle.Generation == ^uint64(0) {
		return errors.New("generation exhausted")
	}
	if !commit {
		return nil
	}
	bundle.Generation++
	bundle.Profiles = &accessProfilesState{Profiles: profiles}
	if bundle.Clients.Clients == nil {
		bundle.Clients.Clients = map[string]oauthClientMetadata{}
	}
	bundle.Clients.Clients[clientID] = cloneOAuthClientMetadata(record)
	return s.commitAuthSnapshotLocked(bundle, false)
}

func (s *Server) adminRecoverOAuthRegistration(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !s.authenticatedAdminCookie(r) || !s.oauthConsentSameOrigin(r) {
		writeJSON(w, 403, map[string]any{"detail": "owner session and same origin required"})
		return
	}
	var input struct {
		ClientID string `json:"client_id"`
		Redirect string `json:"redirect_uri"`
	}
	if err := readBoundedJSON(r, &input); err != nil || input.ClientID == "" || input.Redirect == "" {
		writeJSON(w, 400, map[string]any{"detail": "client and original callback required"})
		return
	}
	releaseAuthAdmission(r)
	if err := s.restoreOriginalOAuthRegistration(input.ClientID, input.Redirect); err != nil {
		writeJSON(w, 409, map[string]any{"detail": err.Error()})
		return
	}
	s.authAudit("oauth_registration_recovered", r, map[string]any{"client_id": input.ClientID})
	writeJSON(w, 200, map[string]any{"ok": true})
}
