package mcpclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/oauth"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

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
