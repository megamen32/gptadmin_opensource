package hub

import (
	"log"
	"net/http"
)

type oauthDiagnosticEndpoint uint8

const (
	oauthDiagnosticAuthorize oauthDiagnosticEndpoint = iota + 1
	oauthDiagnosticToken
)

func oauthDiagnosticClass(endpoint oauthDiagnosticEndpoint, fields map[string]any) (string, string) {
	name := "other"
	switch endpoint {
	case oauthDiagnosticAuthorize:
		name = "authorize"
	case oauthDiagnosticToken:
		name = "token"
	}
	code, _ := fields["error"].(string)
	switch code {
	case "invalid_request", "invalid_client", "invalid_grant", "unauthorized_client", "unsupported_grant_type", "unsupported_response_type", "invalid_scope", "access_denied", "server_error", "temporarily_unavailable":
		return name, code
	default:
		return name, "other"
	}
}

// Only fixed endpoint, status and allowlisted error class enter this diagnostic.
// Preserve the existing wire response; never pass a request or raw error to the log.
func writeOAuthJSON(w http.ResponseWriter, endpoint oauthDiagnosticEndpoint, status int, fields map[string]any) {
	if status >= http.StatusBadRequest {
		name, category := oauthDiagnosticClass(endpoint, fields)
		log.Printf("oauth_response endpoint=%s status=%d error=%s", name, status, category)
	}
	writeJSON(w, status, fields)
}
