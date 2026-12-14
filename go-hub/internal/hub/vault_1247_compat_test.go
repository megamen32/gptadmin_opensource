package hub

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Requires the exact installed 1247 binary; all state is synthetic and isolated.
func TestIndependentAuditSurvives1247Downgrade(t *testing.T) {
	binary := os.Getenv("GPTADMIN_TEST_1247_NODE")
	if binary == "" {
		t.Skip("requires pinned 1247 Node executable")
	}
	s := newSecretTestServer(t)
	s.cfg.AdminPassword = "synthetic-login"
	s.cfg.OAuthClientSecret = "synthetic-signing"
	result := vaultAdmin(t, s, map[string]any{"action": "add", "visibility": "shared", "name": "qa-compat", "value": "fixture-value", "confirm": true}, 200)
	ref := firstString(mapValue(sliceValue(result["items"])[0]), "secret_ref")
	path := filepath.Join(s.cfg.ConfigDir, "independent-vault-audit.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE audit_events (event_id TEXT PRIMARY KEY, vault_id TEXT NOT NULL, started REAL NOT NULL, actor TEXT NOT NULL, destination TEXT NOT NULL, command TEXT NOT NULL, method TEXT NOT NULL, outcome TEXT NOT NULL)`)
	if err == nil {
		_, err = db.Exec(`INSERT INTO audit_events VALUES(?,?,?,?,?,?,?,?)`, strings.Repeat("a", 64), sha256Hex([]byte(ref)), float64(time.Now().Unix()), strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64), "environment", "completed")
	}
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(before)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary)
	cmd.Dir = s.cfg.ConfigDir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + s.cfg.ConfigDir, "GPTADMIN_ROOT=" + s.cfg.ConfigDir, "GPTADMIN_CONFIG_DIR=" + s.cfg.ConfigDir, "GPTADMIN_HUB_HOST=127.0.0.1", "GPTADMIN_HUB_PORT=" + port, "GPTADMIN_AUTH_MODE=legacy", "GPTADMIN_MESH_MODE=off", "PUBLIC_ORIGIN=http://127.0.0.1:" + port, "SHELL_NAME=synthetic-compat", "SHELL_DEFAULT_HOME=" + s.cfg.ConfigDir, "SHELL_TOKEN=synthetic-shell", "CTL_TOKEN=synthetic-ctl", "OAUTH_CLIENT_SECRET=synthetic-signing"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stopped := false
	defer func() {
		if !stopped {
			_ = cmd.Process.Signal(os.Interrupt)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
	}()
	client := http.Client{Timeout: time.Second}
	deadline := time.Now().Add(12 * time.Second)
	verified := false
	for time.Now().Before(deadline) {
		resp, e := client.Get("http://127.0.0.1:" + port + "/version")
		if e == nil {
			var v map[string]any
			json.NewDecoder(resp.Body).Decode(&v)
			resp.Body.Close()
			if intFromAny(v["build_version"]) == 1247 && firstString(v, "git_commit") == "b9d187da6f5ac2ad3d0e1eda43f7eab7a8152d5e" {
				verified = true
				break
			}
		}
		select {
		case <-done:
			stopped = true
			t.Fatal("pinned 1247 exited")
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !verified {
		t.Fatal("pinned 1247 version was not confirmed")
	}
	_ = cmd.Process.Signal(os.Interrupt)
	select {
	case <-done:
		stopped = true
	case <-time.After(5 * time.Second):
		t.Fatal("pinned process did not stop")
	}
	after, err := os.ReadFile(path)
	if err != nil || sha256.Sum256(after) != digest {
		t.Fatal("1247 changed the independent audit database")
	}
	upgraded := New(s.cfg)
	defer upgraded.Close()
	history := vaultAdmin(t, upgraded, map[string]any{"action": "history", "ref": ref}, 200)
	if len(sliceValue(history["events"])) != 1 {
		t.Fatal("re-upgraded API did not read retained independent audit event")
	}
}
