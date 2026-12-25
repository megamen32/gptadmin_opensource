package hub

import (
	"errors"
	"html"
	"net/url"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Profile rows and credential history share an admin lookup namespace.
const oauthBindingPrefix = "oauth-connection-"

// Labels are presentation only; selection carries an explicit connection ID.
func (s *Server) oauthConnectionOptions(registration string, form url.Values) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, record := range s.oauthClients {
		if !record.Revoked && record.RegistrationID == registration {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	sort.Strings(ids)
	var out strings.Builder
	out.WriteString(`<details><summary>Выберите существующее подключение</summary>`)
	for _, id := range ids {
		record := s.oauthClients[id]
		label := record.Alias
		if label == "" {
			label = "Существующее подключение"
		}
		query := copyOAuthForm(form)
		query.Set("connection_id", id)
		query.Del("connection_alias")
		out.WriteString(`<p><a href="/oauth/authorize?` + html.EscapeString(query.Encode()) + `">` + html.EscapeString(label) + `</a></p>`)
	}
	out.WriteString(`</details>`)
	return out.String()
}

func oauthCodeConnection(code oauthCode) string {
	if code.ConnectionID != "" {
		return code.ConnectionID
	}
	return code.ClientID
}

func (s *Server) issueOAuthConnectionRefresh(code oauthCode, resource, redirect string, replacement *oauthRefreshReplacement) (string, managedMCPToken, error) {
	id := newID()
	if code.ConnectionID != "" && code.Reconnect == nil {
		id = strings.TrimPrefix(code.ConnectionID, oauthBindingPrefix)
	}
	token, record, err := oauthRefreshWithID(id, code.ClientID, resource, code.Scope, s.now())
	if err != nil {
		return "", record, err
	}
	record.ConnectionID = strings.TrimPrefix(code.ConnectionID, oauthBindingPrefix)
	record.OAuthBindingID = code.ConnectionID
	s.mu.Lock()
	defer s.mu.Unlock()
	if redirect != "" && slices.Contains(s.oauthClients[oauthCodeConnection(code)].RedirectURIs, redirect) {
		record.OAuthRedirectDigest = oauthRefreshRedirectDigest(redirect)
	}
	if err = s.saveOAuthRefreshGrantLocked(record, replacement); err != nil {
		return "", managedMCPToken{}, err
	}
	return token, record, nil
}

// Each authorization creates a distinct profile binding, never replacing a
// prior grant merely because it shares a registration and callback.
func (s *Server) completeOAuthConnection(code oauthCode) error {
	s.mu.Lock()
	err := s.refreshOAuthClientsStateLocked()
	registration, ok := s.oauthClients[code.ClientID]
	s.mu.Unlock()
	if err != nil || !ok || registration.Revoked || registration.RegistrationID != "" || !slices.Contains(registration.RedirectURIs, code.RedirectURI) {
		return errors.New("registration changed; restart authorization")
	}
	if code.Onboarding != nil && !code.Onboarding.Existing && !code.Onboarding.FullOwner {
		if err := storeOAuthGrantProfile(s, code.Onboarding); err != nil {
			return errors.New("connection profile could not be saved")
		}
	}
	accessProfilesProcessMu.Lock()
	defer accessProfilesProcessMu.Unlock()
	if path := s.accessProfilesStatePath(); path != "" {
		lock, err := acquireAccessProfilesFileLock(path)
		if err != nil {
			return err
		}
		defer ReleaseUpdateLock(lock)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refreshAccessStateLocked(); err != nil {
		return err
	}
	if code.Onboarding != nil && code.Onboarding.Existing {
		current, ok := s.accessProfiles[code.Onboarding.Profile.ID]
		if !ok || oauthReconnectFingerprint(current) != oauthReconnectFingerprint(code.Onboarding.Profile) {
			return errors.New("selected profile changed")
		}
	}
	if code.Onboarding != nil && code.Onboarding.Delegate != nil && code.Onboarding.Delegate.ProfileID != "" {
		grant := code.Onboarding.Delegate
		profile := s.accessProfiles[grant.ProfileID]
		if profile.Version != grant.ProfileVersion || !oauthOwnerDelegableProfile(profile) {
			return errors.New("delegated profile changed")
		}
	}
	if current, ok := s.oauthClients[code.ClientID]; !ok || oauthReconnectFingerprint(current) != oauthReconnectFingerprint(registration) {
		return errors.New("registration changed; restart authorization")
	}
	if _, exists := s.oauthClients[code.ConnectionID]; exists {
		return errors.New("connection already exists")
	}
	alias, err := normalizeOAuthConnectionAlias(code.Alias, code.ConnectionID)
	if err != nil {
		return err
	}
	record := oauthClientMetadata{RegistrationID: code.ClientID, Alias: alias, RedirectURIs: []string{code.RedirectURI}, CreatedAt: s.now().Unix(), Role: "client"}
	if code.Onboarding != nil {
		if code.Onboarding.FullOwner {
			record.Role = "owner"
		} else {
			record.ProfileID = code.Onboarding.Profile.ID
			record.Delegate = code.Onboarding.Delegate
			record.Onboarded = true
			record.ConsentProfileID = record.ProfileID
		}
	}
	s.oauthClients[code.ConnectionID] = record
	registration = s.oauthClients[code.ClientID]
	registration.FirstGrant = false
	s.oauthClients[code.ClientID] = registration
	return s.saveOAuthClientsStateLocked()
}

// A connection made before bindings existed is its own registration record.
// It still needs a name: several accounts of one chat service look the same.
func oauthConnectionRenamable(id string, client oauthClientMetadata, managed bool) bool {
	return !managed && strings.HasPrefix(id, oauthBindingPrefix) == (client.RegistrationID != "")
}

// An alias is presentation metadata, never a registration/client identity.
func normalizeOAuthConnectionAlias(value, id string) (string, error) {
	if !utf8.ValidString(value) || strings.ContainsRune(value, utf8.RuneError) || strings.ContainsFunc(value, unicode.IsControl) {
		return "", errors.New("connection name contains unsupported characters")
	}
	value = strings.TrimSpace(value)
	if len(value) > 80 {
		return "", errors.New("connection name is too long")
	}
	if value == "" {
		suffix := id[max(0, len(id)-6):]
		return "Подключение " + suffix, nil
	}
	return value, nil
}
