package hub

import (
	"net/http"
	"strings"
)

// OAuthRegistrationStatus describes current authority state, not recovery proof.
type OAuthRegistrationStatus struct {
	Status              string `json:"status"`
	RecoveryEligibility string `json:"recovery_eligibility"`
}

func (s *Server) oauthRegistrationStatus(id string) OAuthRegistrationStatus {
	result := OAuthRegistrationStatus{Status: "unavailable", RecoveryEligibility: "unavailable"}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.authContinuityEnabled() && s.effectiveAuthMode() != "writer" {
		result.Status = "non_authoritative_reader"
		return result
	}
	if s.authWriteErrorLocked() != nil || s.refreshOAuthClientsStateLocked() != nil {
		return result
	}
	record, ok := s.oauthClients[id]
	result.Status = registrationState(record, ok)
	return result
}

func registrationState(record oauthClientMetadata, found bool) string {
	switch {
	case !found || record.RegistrationID != "":
		return "absent"
	case record.Revoked:
		return "revoked"
	default:
		return "active"
	}
}

func (s *Server) adminOAuthRegistrationStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !s.ownerMayGrantFullInspection(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "owner authentication required"})
		return
	}
	id := r.URL.Query().Get("client_id")
	if strings.TrimSpace(id) == "" || len(id) > accessProfileMaxStringBytes {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "client_id required"})
		return
	}
	writeJSON(w, http.StatusOK, s.oauthRegistrationStatus(id))
}
