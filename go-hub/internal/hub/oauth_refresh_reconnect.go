package hub

import (
	"errors"
	"strings"
)

var errOAuthRefreshAmbiguous = errors.New("grant lineage unavailable; authorize a new connection")

func oauthRefreshRedirectDigest(redirect string) string { return sha256Hex([]byte(redirect)) }

type oauthRefreshReplacement struct{ clientID, binding, previous string }

func (r oauthRefreshReplacement) active(records map[string]managedMCPToken) (string, error) {
	var previous string
	for id, record := range records {
		if record.TokenKind != "oauth_refresh" || record.OAuthBindingID != r.binding || record.RevokedAt != 0 {
			continue
		}
		if previous != "" || record.ClientID != r.clientID || oauthBindingPrefix+stableManagedConnectionID(record) != r.binding {
			return "", errOAuthRefreshAmbiguous
		}
		previous = id
	}
	if previous == "" {
		return "", errOAuthRefreshAmbiguous
	}
	return previous, nil
}

func (s *Server) prepareOAuthRefreshReplacement(code oauthCode, resource string) (*oauthRefreshReplacement, error) {
	if resource != code.Resource || !strings.HasPrefix(code.ConnectionID, oauthBindingPrefix) || !s.oauthConnectionBelongs(code.ClientID, code.ConnectionID) {
		return nil, errOAuthRefreshAmbiguous
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refreshManagedMCPStateLocked(); err != nil {
		return nil, err
	}
	r := &oauthRefreshReplacement{clientID: code.ClientID, binding: code.ConnectionID}
	var err error
	r.previous, err = r.active(s.managedMCP)
	return r, err
}

func (s *Server) saveOAuthRefreshGrantLocked(record managedMCPToken, replacement *oauthRefreshReplacement) error {
	if err := s.refreshManagedMCPStateLocked(); err != nil {
		return err
	}
	check := func(records map[string]managedMCPToken) error {
		if _, exists := records[record.ID]; exists {
			return errAccessStateConflict
		}
		if replacement != nil {
			previous, err := replacement.active(records)
			if err != nil || previous != replacement.previous || record.ClientID != replacement.clientID || record.OAuthBindingID != replacement.binding || oauthBindingPrefix+stableManagedConnectionID(record) != replacement.binding {
				return errAccessStateConflict
			}
		}
		return nil
	}
	if err := check(s.managedMCP); err != nil {
		return err
	}
	if replacement != nil {
		old := s.managedMCP[replacement.previous]
		old.RevokedAt = s.now().Unix()
		s.managedMCP[old.ID] = old
	}
	s.managedMCP[record.ID] = record
	return s.saveManagedMCPStateCheckedLocked(check)
}
