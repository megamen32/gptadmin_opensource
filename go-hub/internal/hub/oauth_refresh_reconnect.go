package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
)

var errOAuthRefreshAmbiguous = errors.New("previous OAuth grants cannot be safely distinguished; reconnect did not replace them")

// Authorization codes and refresh rotations are two ways to update the same
// grant. The durable compare-and-swap also protects writers in other processes.
type oauthRefreshReplacement struct {
	clientID, resource, scopes, redirectDigest string
	registeredRedirects                        []string
	previous                                   string
}

func oauthRefreshRedirectDigest(redirect string) string {
	digest := sha256.Sum256([]byte(redirect))
	return hex.EncodeToString(digest[:])
}

func oauthRefreshScopes(scope string) string {
	fields := strings.Fields(scope)
	slices.Sort(fields)
	return strings.Join(slices.Compact(fields), " ")
}

func (s *Server) prepareOAuthRefreshReplacement(code oauthCode, resource string) (*oauthRefreshReplacement, error) {
	if resource != code.Resource || !validJWTScopes(code.Scope) {
		return nil, errOAuthRefreshAmbiguous
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refreshOAuthClientsStateLocked(); err != nil {
		return nil, err
	}
	client := s.oauthClients[code.ClientID]
	if client.Revoked || client.FirstGrant || !slices.Contains(client.RedirectURIs, code.RedirectURI) {
		return nil, errOAuthReconnectChanged
	}
	if err := s.refreshManagedMCPStateLocked(); err != nil {
		return nil, err
	}
	replacement := &oauthRefreshReplacement{
		clientID: code.ClientID, resource: resource, scopes: oauthRefreshScopes(code.Scope),
		redirectDigest: oauthRefreshRedirectDigest(code.RedirectURI), registeredRedirects: slices.Clone(client.RedirectURIs),
	}
	previous, err := s.previousOAuthRefresh(s.managedMCP, replacement)
	if err != nil {
		return nil, err
	}
	replacement.previous = previous
	return replacement, nil
}

func (s *Server) previousOAuthRefresh(records map[string]managedMCPToken, replacement *oauthRefreshReplacement) (string, error) {
	now := s.now().Unix()
	previous := ""
	for id, record := range records {
		if record.TokenKind != "oauth_refresh" || record.ClientID != replacement.clientID || record.RevokedAt != 0 || record.ExpiresAt <= now {
			continue
		}
		if normalizePublicURL(record.Audience) != "" && !s.migrationEquivalentResource(record.Audience, replacement.resource) {
			continue
		}
		if validJWTScopes(record.Scope) && oauthRefreshScopes(record.Scope) != replacement.scopes {
			continue
		}
		// A second currently registered callback is independently identifiable.
		// An unlabelled or removed callback cannot establish a different holder.
		if record.OAuthRedirectDigest != "" && record.OAuthRedirectDigest != replacement.redirectDigest {
			if slices.ContainsFunc(replacement.registeredRedirects, func(redirect string) bool {
				return oauthRefreshRedirectDigest(redirect) == record.OAuthRedirectDigest
			}) {
				continue
			}
			return "", errOAuthRefreshAmbiguous
		}
		// Accept a single pre-upgrade row only if the registration has one callback.
		// Issuance time never proves which bearer a connector holds.
		if previous != "" || record.Audience != replacement.resource || !validJWTScopes(record.Scope) || record.TokenDigest == "" ||
			(record.OAuthRedirectDigest == "" && len(replacement.registeredRedirects) != 1) {
			return "", errOAuthRefreshAmbiguous
		}
		previous = id
	}
	return previous, nil
}

func (s *Server) saveOAuthRefreshGrantLocked(record managedMCPToken, replacement *oauthRefreshReplacement) error {
	if err := s.refreshManagedMCPStateLocked(); err != nil {
		return err
	}
	if replacement == nil {
		s.managedMCP[record.ID] = record
		return s.saveManagedMCPStateLocked()
	}
	check := func(latest map[string]managedMCPToken) error {
		previous, err := s.previousOAuthRefresh(latest, replacement)
		if err != nil {
			return err
		}
		if previous != replacement.previous {
			return errAccessStateConflict
		}
		return nil
	}
	if err := check(s.managedMCP); err != nil {
		return err
	}
	if replacement.previous != "" {
		old := s.managedMCP[replacement.previous]
		old.RevokedAt = s.now().Unix()
		s.managedMCP[old.ID] = old
	}
	s.managedMCP[record.ID] = record
	return s.saveManagedMCPStateCheckedLocked(check)
}
