package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sort"
)

const browserGrepMeshTokenKind = "grepmesh_browser"

func browserGrepMeshBindingKey(cfg browserGrepMeshConfig, subject string) string {
	digest := sha256.Sum256([]byte(cfg.ssoURL + "\x00" + cfg.origin + "\x00" + subject))
	return "grepmesh-browser-" + hex.EncodeToString(digest[:])
}

func activeBrowserGrepMeshBinding(records map[string]managedMCPToken, key string, now int64) (managedMCPToken, bool) {
	var found managedMCPToken
	for _, record := range records {
		if record.TokenKind != browserGrepMeshTokenKind || record.ClientID != key || record.RevokedAt != 0 || record.ExpiresAt <= now {
			continue
		}
		if found.ID != "" {
			return managedMCPToken{}, false
		}
		found = record
	}
	return found, found.ID != ""
}

func browserGrepMeshEnrollmentProfile(profile AccessProfile, agents map[string]Agent) bool {
	if !oauthDelegableProfile(profile) || profile.InspectAllFiles || len(profile.AllowedTargets) == 0 || len(profile.AllowedTools) == 0 {
		return false
	}
	for _, tool := range profile.AllowedTools {
		if tool != "search" && tool != "search_text" && tool != "read_text" {
			return false
		}
	}
	for _, target := range profile.AllowedTargets {
		child := agents[target]
		if child.AgentID != target || !isChildMCPAgent(child) || firstString(child.Meta, "child_ref") != "GrepMesh" ||
			approvedTargetIdentity(target, agents) != profile.TargetIdentities[target] {
			return false
		}
	}
	return true
}

var errBrowserGrepMeshAlreadyEnabled = errors.New("GrepMesh Browser is already enabled for this SSO account")

// The owner session grants consent; the separately verified SSO cookie names
// its recipient. Neither a client-supplied subject nor SSO login grants access.
func (s *Server) adminBrowserGrepMeshEnrollment(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"detail": "method not allowed"})
		return
	}
	if !s.authenticatedAdminCookie(r) || (r.Method == http.MethodPost &&
		(s.cfg.PublicOrigin == "" || r.Header.Get("Origin") != s.cfg.PublicOrigin)) {
		browserGrepMeshWriteError(w, browserGrepMeshDenied())
		return
	}
	cfg, err := loadBrowserGrepMeshConfig()
	if err != nil {
		browserGrepMeshWriteError(w, err)
		return
	}
	// Do not forward the Hub owner cookie to the separate SSO verifier.
	ssoCookie, err := r.Cookie("gptadmin_auth")
	if err != nil {
		browserGrepMeshWriteError(w, browserGrepMeshLoginRequired())
		return
	}
	subject, err := browserGrepMeshSSOSubject(r.Context(), cfg, ssoCookie.String())
	if err != nil {
		browserGrepMeshWriteError(w, err)
		return
	}
	if cfg.bindings[subject] != "" {
		writeJSON(w, http.StatusConflict, map[string]string{"detail": "this SSO account already uses an explicitly configured binding"})
		return
	}
	if s.managedMCPStatePath() == "" {
		browserGrepMeshWriteError(w, browserGrepMeshUnavailable())
		return
	}
	key := browserGrepMeshBindingKey(cfg, subject)
	var confirmation struct {
		Subject        string `json:"subject"`
		ProfileID      string `json:"profile_id"`
		ProfileVersion int64  `json:"profile_version"`
	}
	if r.Method == http.MethodPost && (readBoundedJSON(r, &confirmation) != nil || confirmation.Subject != subject) {
		writeJSON(w, http.StatusConflict, map[string]string{"detail": "SSO account changed; review it before enabling GrepMesh Browser"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refreshAccessStateLocked() != nil {
		browserGrepMeshWriteError(w, browserGrepMeshUnavailable())
		return
	}
	now := s.now().Unix()
	active, exists := activeBrowserGrepMeshBinding(s.managedMCP, key, now)
	if r.Method == http.MethodGet {
		agents := targetAgentMap(s.publicAgentsLocked(nil))
		profiles := []AccessProfile{}
		for _, profile := range s.accessProfiles {
			if browserGrepMeshEnrollmentProfile(profile, agents) {
				profiles = append(profiles, profile)
			}
		}
		sort.Slice(profiles, func(i, j int) bool { return profiles[i].ID < profiles[j].ID })
		writeJSON(w, http.StatusOK, map[string]any{"subject": subject, "profiles": profiles, "connection_id": active.ID, "profile_id": active.ProfileID})
		return
	}
	profile := s.accessProfiles[confirmation.ProfileID]
	if profile.Version != confirmation.ProfileVersion || !browserGrepMeshEnrollmentProfile(profile, targetAgentMap(s.publicAgentsLocked(nil))) {
		writeJSON(w, http.StatusConflict, map[string]string{"detail": "select a current read-only profile pinned to approved GrepMesh children and folders"})
		return
	}
	if !exists {
		_, record, issueErr := newManagedMCPToken(key, defaultManagedMCPTokenTTLDays,
			s.origin(r), s.resource(r), accessModeReadonly, profile.ID, "client", now)
		if issueErr != nil {
			browserGrepMeshWriteError(w, browserGrepMeshUnavailable())
			return
		}
		record.ProfileVersion = profile.Version
		record.TokenKind = browserGrepMeshTokenKind
		s.managedMCP[record.ID] = record
		if err := s.saveManagedMCPStateCheckedLocked(func(latest map[string]managedMCPToken) error {
			for _, existing := range latest {
				if existing.TokenKind == browserGrepMeshTokenKind && existing.ClientID == key && existing.RevokedAt == 0 && existing.ExpiresAt > now {
					return errBrowserGrepMeshAlreadyEnabled
				}
			}
			return nil
		}); err != nil && !errors.Is(err, errBrowserGrepMeshAlreadyEnabled) {
			browserGrepMeshWriteError(w, browserGrepMeshUnavailable())
			return
		}
		active, exists = activeBrowserGrepMeshBinding(s.managedMCP, key, now)
	}
	if !exists || active.ProfileID != profile.ID || active.ProfileVersion != profile.Version {
		writeJSON(w, http.StatusConflict, map[string]string{"detail": "revoke the current GrepMesh Browser connection before changing its approved profile"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"connection_id": active.ID, "profile_id": active.ProfileID})
}
