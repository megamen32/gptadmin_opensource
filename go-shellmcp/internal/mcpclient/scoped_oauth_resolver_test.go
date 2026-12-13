package mcpclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/oauth"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestDelegatedTaskTLS(t *testing.T) {
	var revoked atomic.Bool
	var expected atomic.Value
	var denied atomic.Int32
	child := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if r.TLS == nil || json.NewDecoder(r.Body).Decode(&req) != nil || req.Method != "tasks/get" || r.Header.Get("Mcp-Name") != "receipt" {
			t.Error("missing TLS or task routing")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != expected.Load() {
			t.Error("wrong delegated credential")
		}
		if r.Header.Get("Authorization") != "Bearer alice-a" || revoked.Load() {
			denied.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"taskId": "receipt"}})
	}))
	defer child.Close()
	c := New()
	c.HTTP = child.Client()
	defer c.CloseAll()
	c.SetOAuthResolver(func(_ context.Context, a supervisor.Agent) (string, error) { return a.Ref, nil })
	for _, tc := range []struct {
		ref, scope string
		allow      bool
	}{
		{"alice-a", "a", true}, {"bob-a", "b", false}, {"alice-b", "c", false}, {"alice-a", "a", true}, {"alice-a", "a", false},
	} {
		expected.Store("Bearer " + tc.ref)
		revoked.Store(tc.ref == "alice-a" && !tc.allow)
		a := supervisor.Agent{Ref: tc.ref, URL: child.URL, Transport: "streamable-http", Enabled: true, ProtocolVersion: modernProtocolVersion, OAuth: &oauth.Config{Enabled: true}}
		before := denied.Load()
		got, err := c.RequestScoped(context.Background(), a, strings.Repeat(tc.scope, 64), "tasks/get", map[string]any{"taskId": "receipt"})
		if tc.allow && (err != nil || got["taskId"] != "receipt") || !tc.allow && (err == nil || denied.Load() == before) {
			t.Fatalf("%s allow=%v: %v", tc.ref, tc.allow, err)
		}
	}
}

// This tests resolver delegation through the scoped client using real HTTP. It
// is not an end-to-end assertion about provider consent or token issuance.
func TestScopedRemotePreservesConfiguredOAuthResolver(t *testing.T) {
	const token = "synthetic-scoped-oauth-access"
	var requests, resolutions atomic.Int64
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "scoped OAuth authorization missing", http.StatusUnauthorized)
			return
		}
		requests.Add(1)
		remoteSecurityHandler(w, r)
	}))
	defer source.Close()
	client := New()
	defer client.Close("scoped-oauth")
	client.SetOAuthResolver(func(context.Context, supervisor.Agent) (string, error) {
		resolutions.Add(1)
		return token, nil
	})
	agent := supervisor.Agent{Ref: "scoped-oauth", URL: source.URL, Transport: "streamable-http", Enabled: true, OAuth: &oauth.Config{Enabled: true}}
	for call := 0; call < 2; call++ {
		if _, err := client.ListToolsScoped(context.Background(), agent, strings.Repeat("e", 64)); err != nil {
			t.Fatalf("scoped call did not use configured OAuth resolver: %v", err)
		}
	}
	if resolutions.Load() == 0 || requests.Load() == 0 {
		t.Fatal("scoped resolver and authenticated HTTP path were not exercised")
	}
}
