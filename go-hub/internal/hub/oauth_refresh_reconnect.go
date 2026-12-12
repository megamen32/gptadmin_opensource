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
	// previous: sorted ids of the superseded grants, comma-separated.
	previous string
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

// previousOAuthRefresh lists every active refresh grant a reconnect
// supersedes: sorted record ids joined by "," ("" when there is none).
//
// Live 2026-12-11: one connector held two active grants under the same
// client_id and callback (a prior reconnect that was interrupted before the
// code exchange leaves the old grant alive). The former "exactly one"
// rule answered errOAuthRefreshAmbiguous, so the owner could confirm the
// page and the token exchange still failed: the connection never came back.
// Every holder of this client_id, audience and scope set is the same
// connector, so a confirmed reconnect replaces all of them. A grant tied to
// a second currently registered callback is a different connector and stays.
func (s *Server) previousOAuthRefresh(records map[string]managedMCPToken, replacement *oauthRefreshReplacement) (string, error) {
	now := s.now().Unix()
	previous := []string{}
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
		// An unlabelled row is this connector only if the registration has
		// one callback; with several, its holder cannot be established.
		if record.Audience != replacement.resource || !validJWTScopes(record.Scope) || record.TokenDigest == "" ||
			(record.OAuthRedirectDigest == "" && len(replacement.registeredRedirects) != 1) {
			return "", errOAuthRefreshAmbiguous
		}
		previous = append(previous, id)
	}
	slices.Sort(previous)
	return strings.Join(previous, ","), nil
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
	for _, id := range strings.Split(replacement.previous, ",") {
		if id == "" {
			continue
		}
		old := s.managedMCP[id]
		old.RevokedAt = s.now().Unix()
		s.managedMCP[id] = old
	}
	s.managedMCP[record.ID] = record
	return s.saveManagedMCPStateCheckedLocked(check)
}
