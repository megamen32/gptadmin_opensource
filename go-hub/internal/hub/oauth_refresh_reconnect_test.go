package hub

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestOAuthReconnectRefreshAuthorization(t *testing.T) {
	const resource, otherResource = "https://hub.example", "https://other.example"
	const clientID, redirect, otherRedirect = "reconnect-test", "https://client.example/callback", "https://other-client.example/callback"
	const scope = "gptadmin.read gptadmin.exec"
	for _, tc := range []struct {
		name        string
		redirects   []string
		legacyCount int
		otherHolder bool
		ambiguous   bool
	}{
		{name: "adopt one legacy row with a unique callback", redirects: []string{redirect}, legacyCount: 1},
		// Live 2026-12-11: the ChatGPT connector held two active unlabelled grants
		// under one registered callback; refusing them made every reconnect fail
		// after the owner had already confirmed the page.
		{name: "replace duplicate legacy rows with a unique callback", redirects: []string{redirect}, legacyCount: 2},
		{name: "refuse an unattributed legacy row across callbacks", redirects: []string{redirect, otherRedirect}, legacyCount: 1, ambiguous: true},
		{name: "preserve an exact different callback", redirects: []string{redirect, otherRedirect}, otherHolder: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{ConfigDir: t.TempDir(), PublicOrigin: resource, MCPResource: resource, OAuthClientSecret: "fixture-signing-key"}
			s := New(cfg)
			t.Cleanup(func() { _ = s.Close() })
			client := oauthClientMetadata{Role: "client", CreatedAt: 25, RedirectURIs: tc.redirects}
			s.mu.Lock()
			s.oauthClients[clientID] = client
			err := s.saveOAuthClientsStateLocked()
			s.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			unrelated, _, err := s.issueOAuthRefreshToken(clientID, otherResource, scope)
			if err != nil {
				t.Fatal(err)
			}
			var otherHolder string
			if tc.otherHolder {
				otherHolder, _, err = s.issueOAuthRefreshGrant(clientID, resource, scope, otherRedirect, nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			var previous []string
			for range tc.legacyCount {
				token, _, err := s.issueOAuthRefreshToken(clientID, resource, "gptadmin.exec gptadmin.read")
				if err != nil {
					t.Fatal(err)
				}
				previous = append(previous, token)
			}
			if len(previous) == 0 {
				token, _, err := s.issueOAuthRefreshGrant(clientID, resource, scope, redirect, nil)
				if err != nil {
					t.Fatal(err)
				}
				previous = append(previous, token)
			}
			before := len(s.managedMCP)
			verifier := strings.Repeat("a", 43)
			const code = "test-authorization-code"
			s.oauthCodes[code] = oauthCode{Created: time.Now(), ClientID: clientID, RedirectURI: redirect, Resource: resource, Scope: scope, Challenge: pkceChallenge(verifier),
				Reconnect: &oauthReconnectChoice{Before: oauthReconnectBefore(client, nil), Expires: time.Now().Add(time.Minute).Unix()}}
			form := url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "redirect_uri": {redirect}, "resource": {resource}, "code": {code}, "code_verifier": {verifier}}
			response := oauthInventoryRequestBody(t, s, http.MethodPost, "/oauth/token", "", form.Encode(), "application/x-www-form-urlencoded")
			if tc.ambiguous {
				if response.Code != http.StatusBadRequest || len(s.managedMCP) != before {
					t.Fatal("ambiguous reconnect changed grant history", response.Code)
				}
			} else if response.Code != http.StatusOK || len(s.managedMCP) != before+1 {
				t.Fatal("exact reconnect did not append one replacement to history", response.Code)
			}
			for _, token := range previous {
				if _, active := s.oauthRefreshTokenRecord(token, clientID, resource); active != tc.ambiguous {
					t.Fatal("old exact grant had unexpected validity")
				}
			}
			if _, active := s.oauthRefreshTokenRecord(unrelated, clientID, otherResource); !active {
				t.Fatal("unrelated resource grant changed")
			}
			if otherHolder != "" {
				if _, active := s.oauthRefreshTokenRecord(otherHolder, clientID, resource); !active {
					t.Fatal("different registered callback grant changed")
				}
			}
			if oauthReconnectBefore(s.oauthClients[clientID], nil) != oauthReconnectBefore(client, nil) {
				t.Fatal("keep reconnect modified its registration")
			}
		})
	}
}

func TestOAuthReconnectRefreshRejectsStaleReplacement(t *testing.T) {
	const resource, redirect, clientID = "https://hub.example", "https://client.example/callback", "reconnect-test"
	const scope = "gptadmin.read gptadmin.exec"
	cfg := Config{ConfigDir: t.TempDir(), PublicOrigin: resource, MCPResource: resource, OAuthClientSecret: "fixture-signing-key"}
	first := New(cfg)
	t.Cleanup(func() { _ = first.Close() })
	first.mu.Lock()
	first.oauthClients[clientID] = oauthClientMetadata{CreatedAt: 25, RedirectURIs: []string{redirect}}
	err := first.saveOAuthClientsStateLocked()
	first.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	second := New(cfg)
	t.Cleanup(func() { _ = second.Close() })
	code := oauthCode{ClientID: clientID, Resource: resource, RedirectURI: redirect, Scope: scope}
	stale, err := second.prepareOAuthRefreshReplacement(code, resource)
	if err != nil {
		t.Fatal(err)
	}
	active, _, err := first.issueOAuthRefreshGrant(clientID, resource, scope, redirect, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := second.issueOAuthRefreshGrant(clientID, resource, scope, redirect, stale); !errors.Is(err, errAccessStateConflict) {
		t.Fatalf("stale reconnect did not fail closed: %v", err)
	}
	if _, ok := second.oauthRefreshTokenRecord(active, clientID, resource); !ok || len(second.managedMCP) != 1 {
		t.Fatal("stale reconnect touched the concurrent grant")
	}
}
