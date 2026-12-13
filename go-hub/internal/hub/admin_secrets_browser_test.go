package hub

import (
	"bytes"
	"context"
	"log"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Build admin-ui first, then set VAULT_BROWSER_TEST=1 with Playwright on NODE_PATH.
func TestAdminSecretsBrowser(t *testing.T) {
	if os.Getenv("VAULT_BROWSER_TEST") != "1" {
		t.Skip("requires built UI and Playwright")
	}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	s := newSecretTestServer(t)
	s.cfg.AdminPassword = "synthetic-login"
	s.cfg.OAuthClientSecret = "synthetic-signing"
	vaultProfile(t, s, "developer", []string{"secret_status", "secret_request", "schema"})
	if w := accessProfileTestRequest(t, s, "PUT", "/admin/api/instruction-sets/qa-rules", map[string]any{"content": "Independent QA instructions"}, map[string]string{"If-Match": "*"}); w.Code != 200 {
		t.Fatalf("instructions %d", w.Code)
	}
	dist, err := filepath.Abs("../../../admin-ui/dist")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dist, filepath.Join(s.cfg.PublicDir, "admin")); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(s.Handler())
	defer server.Close()
	s.cfg.PublicOrigin = server.URL
	s.cfg.MCPResource = server.URL
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "testdata/vault_browser.cjs")
	alice, _ := vaultClient(t, s, "QA-Alice")
	bob, _ := vaultClient(t, s, "QA-Bob")
	cmd.Env = append(os.Environ(), "QA_URL="+server.URL, "QA_CLIENT="+alice, "QA_OTHER="+bob)
	output, err := cmd.CombinedOutput()
	server.Close()
	audit, readErr := os.ReadFile(s.auditStatePath())
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, data := range [][]byte{audit, logs.Bytes(), output} {
		if bytes.Contains(data, []byte("synthetic-vault-value")) {
			t.Fatal("value reached logs")
		}
	}
	if err != nil {
		t.Fatalf("browser: %v: %s", err, output)
	}
	for _, action := range []string{"vault_add", "vault_replace", "vault_delete"} {
		if !bytes.Contains(audit, []byte(action)) {
			t.Fatal("missing audit event", action)
		}
	}
	t.Log(string(output))
}
