package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// Node intentionally embeds a local executor, even when its service inherits
// environment variables intended for a separate SSH-backed ShellMCP instance.
// Exercise the real Node HTTP admission, durable queue and local subprocess.
func TestNodeIgnoresAmbientSSHConfiguration(t *testing.T) {
	t.Setenv(diagnosticsSocketEnv, "")
	dir := t.TempDir()
	t.Setenv("SSH_HOST", "127.0.0.1")
	t.Setenv("SSH_PORT", "1")
	t.Setenv("SSH_USER", "ssh-environment-fixture")
	t.Setenv("SSH_PASSWORD", "fixture-only-password")
	t.Setenv("SSH_KEY_PATH", filepath.Join(dir, "missing-private-key"))
	t.Setenv("SSH_KNOWN_HOSTS_FILE", filepath.Join(dir, "missing-known-hosts"))
	fromEnv := shell.FromEnv()
	if fromEnv.SSHHost == "" || fromEnv.SSHUser == "" || fromEnv.SSHKnownHosts == "" {
		t.Fatal("SSH fixture was not loaded from the environment")
	}
	currentUser, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	executor := shell.Config{
		Name: "local-with-ssh-env", BaseURL: base, IdentityDir: filepath.Join(dir, "identity"),
		SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"),
		ExecTimeout: 5, QueueTimeout: 1, PollInterval: time.Second, HeartbeatInterval: time.Second,
		DefaultUser: currentUser.Username, DefaultHome: dir, DefaultCwd: dir,
		SSHHost: fromEnv.SSHHost, SSHPort: fromEnv.SSHPort, SSHUser: fromEnv.SSHUser,
		SSHPassword: fromEnv.SSHPassword, SSHKeyPath: fromEnv.SSHKeyPath, SSHKnownHosts: fromEnv.SSHKnownHosts,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, listener, hub.Config{
			ConfigDir: filepath.Join(dir, "hub"), CtlToken: "ssh-boundary-control", ShellToken: "ssh-boundary-shell",
			DefaultTimeout: 5 * time.Second,
		}, executor)
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	client := &http.Client{Timeout: 8 * time.Second}
	request := func(method, path string, body any) map[string]any {
		t.Helper()
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(method, base+path, bytes.NewReader(encoded))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer ssh-boundary-control")
		req.Header.Set("Content-Type", "application/json")
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s: HTTP %d: %s", path, response.StatusCode, raw)
		}
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	marker := filepath.Join(dir, "local-executor-marker")
	admission := request(http.MethodPost, "/mcp-relay/call", map[string]any{
		"target": "shell:local-with-ssh-env", "tool": "shell_exec", "background": true,
		"arguments": map[string]any{"argv": []string{executable, "-test.run=^TestNodeSSHEnvironmentLocalProcess$", "--", marker}, "timeout": 5},
	})
	jobID, _ := admission["job_id"].(string)
	if jobID == "" {
		t.Fatalf("queue admission did not create a job: %v", admission)
	}
	deadline := time.Now().Add(15 * time.Second)
	var result map[string]any
	for time.Now().Before(deadline) {
		result = request(http.MethodGet, "/mcp-relay/job/"+jobID+"?detail=full", nil)
		if result["status"] == "completed" || result["status"] == "failed" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if result["status"] != "completed" {
		t.Fatalf("ambient SSH settings prevented local execution: %v", result)
	}
	contents, err := os.ReadFile(marker)
	if err != nil || string(contents) != "node-local-executor" {
		t.Fatalf("queued command did not execute on the local node: %q, %v", contents, err)
	}
}

func TestNodeSSHEnvironmentLocalProcess(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--" {
		return
	}
	if err := os.WriteFile(os.Args[len(os.Args)-1], []byte("node-local-executor"), 0600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Print("node-local-executor")
	os.Exit(0)
}
