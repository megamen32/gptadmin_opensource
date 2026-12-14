package hub

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestCapabilitiesBrowser(t *testing.T) {
	if os.Getenv("CAPABILITIES_BROWSER_TEST") != "1" {
		t.Skip("requires built UI and Playwright")
	}
	s := newSecretTestServer(t)
	defer s.Close()
	s.cfg.AdminPassword = "synthetic-login"
	s.cfg.OAuthClientSecret = "synthetic-signing"
	s.agents["shell:fixture"] = &Agent{AgentID: "shell:fixture", Name: "QA machine", Kind: "virtual_shell", Status: "online", Transport: "long_poll", LastSeen: nowFloat(), Meta: map[string]any{"approved": true}}
	dist, err := filepath.Abs("../../../admin-ui/dist")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(dist, filepath.Join(s.cfg.PublicDir, "admin")); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(s.Handler())
	defer server.Close()
	s.cfg.PublicOrigin = server.URL
	s.cfg.MCPResource = server.URL
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "testdata/capabilities_browser.cjs")
	cmd.Env = append(os.Environ(), "QA_URL="+server.URL)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser: %v: %s", err, output)
	} else {
		t.Log(string(output))
	}
}
