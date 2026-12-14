package hub

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestOAuthArchiveBrowser(t *testing.T) {
	if os.Getenv("OAUTH_BROWSER_TEST") != "1" {
		t.Skip("requires Playwright and Chrome")
	}
	s := authContinuityNode(t, "writer", "")
	s.cfg.AdminPassword = "synthetic-password"
	server := httptest.NewUnstartedServer(s.Handler())
	s.cfg.PublicOrigin = "http://" + server.Listener.Addr().String()
	s.cfg.MCPResource = s.cfg.PublicOrigin
	callback := "https://actual.example/cb?x=1&y=2"
	record := oauthClientMetadata{CreatedAt: 42, Role: "client", RedirectURIs: []string{callback}}
	revoked := record
	revoked.Revoked = true
	if err := writeAccessStateJSON(filepath.Join(s.cfg.ConfigDir, oauthClientsStateFilename), oauthClientsState{Clients: map[string]oauthClientMetadata{"fixture-registration": record, "revoked": revoked}}, oauthClientsStateMaxBytes); err != nil {
		t.Fatal(err)
	}
	server.Start()
	defer server.Close()
	cmd := exec.Command("python3", "../../../tests/oauth_archive_browser.py", server.URL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
