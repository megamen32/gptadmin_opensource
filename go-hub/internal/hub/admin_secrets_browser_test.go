package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	mux := http.NewServeMux()
	mux.Handle("/", s.Handler())
	mux.HandleFunc("/__qa/synthetic-history", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Ref string `json:"ref"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input) != nil || s.secretStore.visibleOwner(input.Ref, []string{"", "owner"}) == "" {
			http.Error(w, "invalid synthetic fixture", http.StatusBadRequest)
			return
		}
		record := vaultUseRecord{IDs: []string{sha256Hex([]byte(input.Ref))}, Actor: strings.Repeat("a", 64), Destination: strings.Repeat("b", 64), Command: strings.Repeat("c", 64), Method: "environment", Operation: strings.Repeat("d", 64), Started: float64(time.Now().Unix()), Outcome: "completed"}
		if err := s.putIndependentVaultUse("synthetic-browser", record, 24); err != nil {
			http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	origin := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
	s.cfg.PublicOrigin = origin
	s.cfg.MCPResource = origin
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "testdata/vault_browser.cjs")
	alice, _ := vaultClient(t, s, "QA-Alice")
	bob, _ := vaultClient(t, s, "QA-Bob")
	cmd.Env = append(os.Environ(), "QA_URL="+origin, "QA_CLIENT="+alice, "QA_OTHER="+bob)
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
