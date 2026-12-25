package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
)

const (
	oauthClientsStateFilename = "oauth_clients_state.json"
	oauthClientsStateMaxBytes = 128 << 10
	oauthClientsMaxItems      = 256
	oauthRedirectMaxItems     = 16
	oauthRedirectMaxBytes     = 2048
)

// oauthClientMetadata contains only registration metadata. Client secrets and
// issued bearer tokens deliberately have no field in this durable state.
type oauthClientMetadata struct {
	SecretSet           string           `json:"secret_set,omitempty"`
	InstructionOverride string           `json:"instruction_override,omitempty"`
	DisabledTools       []string         `json:"disabled_tools,omitempty"`
	RegistrationID      string           `json:"registration_id,omitempty"`
	Alias               string           `json:"alias,omitempty"`
	ClientName          string           `json:"client_name,omitempty"`
	Role                string           `json:"role,omitempty"`
	RedirectURIs        []string         `json:"redirect_uris,omitempty"`
	ProfileID           string           `json:"profile_id,omitempty"`
	BindingRevision     uint64           `json:"binding_revision,omitempty"`
	CreatedAt           int64            `json:"created_at"`
	FirstGrant          bool             `json:"first_grant,omitempty"`
	Onboarded           bool             `json:"onboarded,omitempty"`
	Delegate            *oauthDelegation `json:"delegate,omitempty"`
	Revoked             bool             `json:"revoked,omitempty"`
	ConsentRevision     string           `json:"consent_revision,omitempty"`
	ConsentProfileID    string           `json:"consent_profile_id,omitempty"`
}

type oauthClientsState struct {
	Clients map[string]oauthClientMetadata `json:"clients"`
}

func oauthHasOwnerRole(client oauthClientMetadata) bool {
	return !client.Revoked && client.Role == "owner"
}

func oauthHasFullOwnerShape(client oauthClientMetadata) bool {
	return oauthHasOwnerRole(client) && client.ProfileID == "" && !client.Onboarded && client.Delegate == nil
}

func (s *Server) oauthClientsStatePath() string {
	if s.cfg.ConfigDir == "" {
		return ""
	}
	return filepath.Join(s.authStoreDir(), oauthClientsStateFilename)
}

func cloneOAuthClientMetadata(metadata oauthClientMetadata) oauthClientMetadata {
	metadata.RedirectURIs = append([]string(nil), metadata.RedirectURIs...)
	return metadata
}

func (s *Server) oauthConnectionBelongs(registration, connection string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refreshOAuthClientsStateLocked() != nil {
		return false
	}
	record, ok := s.oauthClients[connection]
	parent, registered := s.oauthClients[registration]
	return registered && !parent.Revoked && parent.RegistrationID == "" && ok && !record.Revoked && record.RegistrationID == registration
}

func (s *Server) oauthRegistrationValid(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refreshOAuthClientsStateLocked() != nil {
		return false
	}
	client, ok := s.oauthClients[id]
	return ok && !client.Revoked && client.RegistrationID == ""
}

func validateOAuthClientMetadata(clientID string, metadata oauthClientMetadata) error {
	if len(metadata.RegistrationID) > accessProfileMaxStringBytes || len(metadata.Alias) > 80 {
		return errors.New("invalid OAuth connection metadata")
	}
	if strings.TrimSpace(clientID) == "" || len([]byte(clientID)) > accessProfileMaxStringBytes {
		return errors.New("invalid OAuth client_id in state")
	}
	if metadata.CreatedAt <= 0 {
		return fmt.Errorf("invalid OAuth client %q created_at", clientID)
	}
	if _, err := validateOAuthRedirectURIs(metadata.RedirectURIs); err != nil {
		return fmt.Errorf("invalid OAuth client %q: %w", clientID, err)
	}
	if len([]byte(metadata.ProfileID)) > accessProfileMaxStringBytes {
		return fmt.Errorf("invalid OAuth client %q profile_id", clientID)
	}
	return nil
}

func validateOAuthRedirectURIs(values []string) ([]string, error) {
	if len(values) > oauthRedirectMaxItems {
		return nil, errors.New("too many redirect_uris")
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || len([]byte(value)) > oauthRedirectMaxBytes {
			return nil, errors.New("redirect_uri is empty or too long")
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out, nil
}

func oauthRedirectURIsFromRequest(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	values, ok := raw.([]any)
	if !ok {
		return nil, errors.New("redirect_uris must be an array")
	}
	redirects := make([]string, 0, len(values))
	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			return nil, errors.New("redirect_uris must contain strings")
		}
		redirects = append(redirects, text)
	}
	return validateOAuthRedirectURIs(redirects)
}

func (s *Server) oauthClientAllowsRedirect(clientID, redirectURI string) bool {
	allowed, registered := s.oauthClientRedirectPolicy(clientID, redirectURI)
	return !registered || allowed
}

func (s *Server) oauthClientRedirectPolicy(clientID, redirectURI string) (bool, bool) {
	s.mu.Lock()
	if err := s.refreshOAuthClientsStateLocked(); err != nil {
		s.mu.Unlock()
		return false, true
	}
	metadata, registered := s.oauthClients[clientID]
	s.mu.Unlock()
	if !registered {
		return false, false
	}
	if metadata.RegistrationID != "" || metadata.Revoked {
		return false, true
	}
	for _, allowed := range metadata.RedirectURIs {
		if allowed == redirectURI {
			return true, true
		}
	}
	return false, true
}

func oauthClientInventory(metadata oauthClientMetadata, clientID string) managedMCPToken {
	status := "registered"
	if metadata.Revoked {
		status = "revoked"
	}
	return managedMCPToken{
		BootstrapLabel:  metadata.Alias,
		ID:              clientID,
		ClientID:        clientID,
		TokenKind:       "oauth",
		Role:            metadata.Role,
		Status:          status,
		RedirectURIs:    append([]string(nil), metadata.RedirectURIs...),
		ProfileID:       metadata.ProfileID,
		DisabledTools:   append([]string(nil), metadata.DisabledTools...),
		BindingRevision: metadata.BindingRevision,
		IssuedAt:        metadata.CreatedAt,
		CreatedAt:       metadata.CreatedAt,
	}
}

func readOAuthRegistrationJSON(r *http.Request, dst any) error {
	body, err := io.ReadAll(http.MaxBytesReader(nilWriter{}, r.Body, oauthClientsStateMaxBytes))
	if err != nil {
		return err
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return errors.New("empty JSON body")
	}
	return json.Unmarshal(body, dst)
}
