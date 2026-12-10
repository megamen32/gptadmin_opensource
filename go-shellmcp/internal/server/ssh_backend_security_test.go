package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func sshServerTestKnownHosts(t *testing.T, addresses ...string) string {
	t.Helper()
	if len(addresses) == 0 {
		addresses = []string{"127.0.0.1"}
	}
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, []byte(knownhosts.Line(addresses, key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sshServerTestConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		Token:         "ssh-backend-test",
		Name:          "ssh-backend-test",
		SpillDir:      t.TempDir(),
		LogLimit:      8192,
		ExecTimeout:   3,
		SSHHost:       "127.0.0.1",
		SSHUser:       "test-user",
		SSHPassword:   "test-password",
		SSHKnownHosts: sshServerTestKnownHosts(t),
	}
}

func newSSHServerTest(t *testing.T, cfg Config) *Server {
	t.Helper()
	s := New(cfg)
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close server: %v", err)
		}
	})
	return s
}

func TestSSHKnownHostsConfigurationIsResolvedBeforeServerConstruction(t *testing.T) {
	knownHosts := sshServerTestKnownHosts(t)
	for _, key := range []string{"SSH_KEY_PATH", "SSH_KEY_FILE", "SSH_KEY"} {
		t.Setenv(key, "")
	}
	t.Setenv("SSH_HOST", "127.0.0.1")
	t.Setenv("SSH_USER", "test-user")
	t.Setenv("SSH_PASSWORD", "test-password")
	t.Setenv("SSH_KNOWN_HOSTS_FILE", knownHosts)

	cfg := FromEnv()
	if cfg.SSHKnownHosts != knownHosts {
		t.Fatalf("SSH_KNOWN_HOSTS_FILE was not loaded: got %q want %q", cfg.SSHKnownHosts, knownHosts)
	}
	// An embedded Node can deliberately clear SSH fields after FromEnv.
	// New must use the resolved Config instead of reading SSH settings again.
	t.Setenv("SSH_HOST", "changed.invalid")
	t.Setenv("SSH_KNOWN_HOSTS_FILE", filepath.Join(t.TempDir(), "does-not-exist"))
	cfg.IdentityDir, cfg.AuditLog, cfg.MCPConfig, cfg.HubURL = "", "", "", ""
	cfg.SpillDir, cfg.OutboxDir = t.TempDir(), ""
	s := newSSHServerTest(t, cfg)
	if s.sshClient == nil {
		t.Fatal("resolved known_hosts was not forwarded to the SSH client")
	}
	if got := s.sshClient.Host(); got != "127.0.0.1" {
		t.Fatalf("New reread ambient SSH configuration: host=%q", got)
	}
}

// These are local dispatch unit tests. No SSH listener or fleet host is used.
// OnStarted observes any accidental local child process without requiring a
// command that modifies the test machine.
func TestSSHInitializationFailureNeverUsesLocalExecutor(t *testing.T) {
	tests := []struct {
		name   string
		change func(*testing.T, *Config)
	}{
		{"host_only", func(t *testing.T, cfg *Config) {
			cfg.SSHUser, cfg.SSHPassword, cfg.SSHKnownHosts = "", "", ""
		}},
		{"user_only", func(t *testing.T, cfg *Config) {
			cfg.SSHHost, cfg.SSHPassword, cfg.SSHKnownHosts = "", "", ""
		}},
		{"password_only", func(t *testing.T, cfg *Config) {
			cfg.SSHHost, cfg.SSHUser, cfg.SSHKnownHosts = "", "", ""
		}},
		{"key_only", func(t *testing.T, cfg *Config) {
			cfg.SSHHost, cfg.SSHUser, cfg.SSHPassword, cfg.SSHKnownHosts = "", "", "", ""
			cfg.SSHKeyPath = filepath.Join(t.TempDir(), "missing-key")
		}},
		{"known_hosts_only", func(t *testing.T, cfg *Config) {
			cfg.SSHHost, cfg.SSHUser, cfg.SSHPassword = "", "", ""
		}},
		{"blank_host", func(t *testing.T, cfg *Config) { cfg.SSHHost = " \t" }},
		{"blank_user", func(t *testing.T, cfg *Config) { cfg.SSHUser = " \t" }},
		{"missing_credentials", func(t *testing.T, cfg *Config) { cfg.SSHPassword = "" }},
		{"missing_private_key", func(t *testing.T, cfg *Config) {
			cfg.SSHKeyPath = filepath.Join(t.TempDir(), "missing-key")
		}},
		{"malformed_private_key", func(t *testing.T, cfg *Config) {
			cfg.SSHKeyPath = filepath.Join(t.TempDir(), "invalid-key")
			if err := os.WriteFile(cfg.SSHKeyPath, []byte("not a private key\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"missing_known_hosts", func(t *testing.T, cfg *Config) { cfg.SSHKnownHosts = "" }},
		{"unreadable_known_hosts", func(t *testing.T, cfg *Config) {
			cfg.SSHKnownHosts = filepath.Join(t.TempDir(), "missing-known-hosts")
		}},
		{"malformed_known_hosts", func(t *testing.T, cfg *Config) {
			cfg.SSHKnownHosts = filepath.Join(t.TempDir(), "invalid-known-hosts")
			if err := os.WriteFile(cfg.SSHKnownHosts, []byte("not a known-hosts entry\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := sshServerTestConfig(t)
			tt.change(t, &cfg)
			s := newSSHServerTest(t, cfg)
			if s.sshClient != nil {
				t.Fatal("invalid SSH configuration unexpectedly created a client")
			}
			for _, stream := range []bool{false, true} {
				var started atomic.Int32
				req := shell.Request{
					Cmd:       "printf ssh-local-fallback-probe",
					RunAsUser: "root",
					Timeout:   3,
					SpillDir:  cfg.SpillDir,
					OnStarted: func(int) error { started.Add(1); return nil },
				}
				var result shell.Result
				var output strings.Builder
				if stream {
					result = s.runShellStream(context.Background(), req, func(e shell.Event) {
						if e.Type == "chunk" {
							output.WriteString(e.Data)
						}
					})
				} else {
					result = s.runShell(context.Background(), req)
				}
				if started.Load() != 0 || result.Stdout != "" || output.Len() != 0 {
					t.Fatalf("stream=%v: failed SSH started a local command: started=%d result=%+v output=%q", stream, started.Load(), result, output.String())
				}
				if result.ReturnCode != -1 || !strings.Contains(strings.ToLower(result.Error), "ssh") {
					t.Fatalf("stream=%v: expected explicit SSH error, got %+v", stream, result)
				}
			}
		})
	}
}

func TestExplicitLocalConfigurationDoesNotReadAmbientSSH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX printf")
	}
	t.Setenv("SSH_HOST", "127.0.0.1")
	t.Setenv("SSH_USER", "test-user")
	t.Setenv("SSH_PASSWORD", "test-password")
	t.Setenv("SSH_KNOWN_HOSTS_FILE", sshServerTestKnownHosts(t))
	s := newSSHServerTest(t, Config{SpillDir: t.TempDir(), LogLimit: 8192, ExecTimeout: 3, SSHPort: 22})
	for _, stream := range []bool{false, true} {
		req := shell.Request{Cmd: "printf explicit-local-backend", RunAsUser: "root", Timeout: 3, SpillDir: s.cfg.SpillDir}
		var result shell.Result
		if stream {
			result = s.runShellStream(context.Background(), req, func(shell.Event) {})
		} else {
			result = s.runShell(context.Background(), req)
		}
		if result.Error != "" || result.ReturnCode != 0 || result.Stdout != "explicit-local-backend" {
			t.Fatalf("stream=%v: explicit local configuration stopped working: %+v", stream, result)
		}
	}
}

func TestSSHBackgroundRequestsNeverCreateLocalJobs(t *testing.T) {
	for _, initialized := range []bool{false, true} {
		for _, endpoint := range []string{"/exec", "/exec/callback", "mcpShellExec"} {
			name := "invalid"
			if initialized {
				name = "initialized"
			}
			t.Run(name+endpoint, func(t *testing.T) {
				cfg := sshServerTestConfig(t)
				if !initialized {
					cfg.SSHKeyPath = filepath.Join(t.TempDir(), "missing-key")
				}
				s := newSSHServerTest(t, cfg)
				if (s.sshClient != nil) != initialized {
					t.Fatalf("unexpected SSH initialization state: client=%v want initialized=%v", s.sshClient != nil, initialized)
				}
				args := map[string]any{"cmd": "printf ssh-background-probe", "background": true, "run_as_user": "root"}
				if endpoint == "mcpShellExec" {
					result, err := s.mcpShellExec(context.Background(), args)
					if err == nil || !strings.Contains(strings.ToLower(err.Error()), "ssh") || result != nil {
						t.Errorf("MCP accepted SSH as a local background job: result=%v err=%v", result, err)
					}
				} else {
					if endpoint == "/exec/callback" {
						// With no job_id, callbacks historically use the local job
						// manager even when background was not requested.
						delete(args, "background")
					}
					body, err := json.Marshal(args)
					if err != nil {
						t.Fatal(err)
					}
					req := httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
					req.Header.Set("Authorization", "Bearer "+cfg.Token)
					rec := httptest.NewRecorder()
					s.Handler().ServeHTTP(rec, req)
					if rec.Code < 400 || !strings.Contains(strings.ToLower(rec.Body.String()), "ssh") {
						t.Errorf("HTTP accepted SSH as a local background job: code=%d body=%s", rec.Code, rec.Body.String())
					}
				}
				if jobs := s.jobs.List(); len(jobs) != 0 {
					t.Fatalf("SSH request created %d local jobs", len(jobs))
				}
			})
		}
	}
}

func TestSSHHTTPStreamRejectsUnavailableOrUnsupportedBackend(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
	}{
		{"initialization_failure", map[string]any{"cmd": "printf ssh-stream-probe"}},
		{"background", map[string]any{"cmd": "printf ssh-stream-probe", "background": true}},
		{"argv", map[string]any{"argv": []string{"printf", "ssh-stream-probe"}}},
		{"stdin", map[string]any{"cmd": "cat", "stdin": "ssh-stream-probe"}},
	}
	for _, endpoint := range []string{"/exec/live", "/exec/stream"} {
		for _, tc := range cases {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				cfg := sshServerTestConfig(t)
				if tc.name == "initialization_failure" {
					cfg.SSHKeyPath = filepath.Join(t.TempDir(), "missing-key")
				}
				s := newSSHServerTest(t, cfg)
				args := map[string]any{"run_as_user": "root"}
				for key, value := range tc.args {
					args[key] = value
				}
				body, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+cfg.Token)
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("SSH failure was not rejected before streaming headers: code=%d body=%s", rec.Code, rec.Body.String())
				}
				var failure struct {
					Error string `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &failure); err != nil {
					t.Fatalf("expected JSON error, got %q: %v", rec.Body.String(), err)
				}
				if !strings.Contains(strings.ToLower(failure.Error), "ssh") || strings.Contains(rec.Body.String(), "ssh-stream-probe") {
					t.Fatalf("SSH failure was hidden or command output appeared: %s", rec.Body.String())
				}
				if jobs := s.jobs.List(); len(jobs) != 0 {
					t.Fatalf("SSH stream request created %d local jobs", len(jobs))
				}
			})
		}
	}
}

func TestSSHHTTPStreamReportsConnectionFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			// Close a harmless loopback connection before the SSH handshake.
			// This tests transport error propagation, not a remote deployment.
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	for _, endpoint := range []string{"/exec/live", "/exec/stream"} {
		t.Run(endpoint, func(t *testing.T) {
			cfg := sshServerTestConfig(t)
			cfg.SSHPort = listener.Addr().(*net.TCPAddr).Port
			cfg.SSHKnownHosts = sshServerTestKnownHosts(t, listener.Addr().String())
			s := newSSHServerTest(t, cfg)
			if s.sshClient == nil {
				t.Fatal("SSH transport fixture was not initialized")
			}
			req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"cmd":"printf ssh-stream-probe","run_as_user":"root","timeout":3}`))
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected failure after stream start, got HTTP %d: %s", rec.Code, rec.Body.String())
			}
			var events []shell.Event
			for _, line := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				line = strings.TrimPrefix(line, "data: ")
				var event shell.Event
				if err := json.Unmarshal([]byte(line), &event); err != nil {
					t.Fatalf("invalid streamed event %q: %v", line, err)
				}
				events = append(events, event)
			}
			if len(events) != 1 || events[0].Type != "exit" || events[0].ReturnCode != -1 || !strings.Contains(strings.ToLower(events[0].Error), "ssh") {
				t.Fatalf("runtime SSH error did not produce one terminal failure: events=%+v body=%q", events, rec.Body.String())
			}
			if jobs := s.jobs.List(); len(jobs) != 0 {
				t.Fatalf("SSH transport failure created %d local jobs", len(jobs))
			}
		})
	}
	if accepted.Load() != 2 {
		t.Fatalf("expected two real loopback transport attempts, got %d", accepted.Load())
	}
}
