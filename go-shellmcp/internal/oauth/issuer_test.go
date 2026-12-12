package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

func TestStartScopesRegisteredClientToExactIssuer(t *testing.T) {
	var server *httptest.Server
	var slash atomic.Bool
	var registrations atomic.Int32
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuer := "https://" + r.Host
		if slash.Load() {
			issuer += "/"
		}
		switch r.URL.Path {
		case "/mcp":
			w.WriteHeader(http.StatusUnauthorized)
		case "/mcp/.well-known/oauth-protected-resource":
			json.NewEncoder(w).Encode(protectedMetadata{Resource: server.URL + "/mcp", AuthorizationServers: []string{issuer}})
		case "/.well-known/oauth-authorization-server":
			json.NewEncoder(w).Encode(authorizationMetadata{Issuer: issuer, AuthorizationEndpoint: server.URL + "/authorize", TokenEndpoint: server.URL + "/token", RegistrationEndpoint: server.URL + "/register"})
		case "/register":
			var registration struct {
				Redirects []string `json:"redirect_uris"`
			}
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&registration) != nil || len(registration.Redirects) != 1 {
				http.Error(w, "invalid registration", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"client_id":"client-%d"}`, registrations.Add(1))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	m := New("", "http://localhost:1234", server.Client())
	start := func() string {
		t.Helper()
		result, err := m.Start(context.Background(), "child", server.URL+"/mcp", Config{Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(result.AuthorizationURL)
		if err != nil {
			t.Fatal(err)
		}
		return u.Query().Get("client_id")
	}
	if got := start(); got != "client-1" {
		t.Fatalf("first client = %q", got)
	}
	if got := start(); got != "client-1" {
		t.Fatalf("same issuer client = %q", got)
	}
	slash.Store(true)
	if got := start(); got != "client-2" {
		t.Fatalf("distinct issuer reused client: %q", got)
	}
	if got := start(); got != "client-2" {
		t.Fatalf("same slash issuer client = %q", got)
	}
	if got := registrations.Load(); got != 2 {
		t.Fatalf("registrations = %d, want 2", got)
	}
}
