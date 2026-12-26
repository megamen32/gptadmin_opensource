package hub

import (
	"errors"
	"net/http"
)

var errOAuthConnectionInactive = errors.New("OAuth connection is not active")
var errOAuthClientStateUnavailable = errors.New("OAuth client state is unavailable")

// A concurrent revoke is an invalid grant, not an internal server failure.
func oauthAccessIssueFailure(err error) (int, string, string) {
	if errors.Is(err, errOAuthConnectionInactive) {
		return http.StatusBadRequest, "invalid_grant", "OAuth connection is no longer active; restart authorization"
	}
	if errors.Is(err, errOAuthClientStateUnavailable) {
		return http.StatusServiceUnavailable, "temporarily_unavailable", "OAuth client state is temporarily unavailable"
	}
	return http.StatusInternalServerError, "server_error", "OAuth token issuance failed"
}
func writeOAuthAccessIssueFailure(w http.ResponseWriter, err error) {
	status, code, description := oauthAccessIssueFailure(err)
	writeOAuthJSON(w, oauthDiagnosticToken, status, map[string]any{"error": code, "error_description": description})
}
