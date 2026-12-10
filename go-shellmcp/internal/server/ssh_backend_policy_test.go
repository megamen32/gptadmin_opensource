package server

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/sshexec"
)

// Policy tests use only supplied values. The separate backend integration tests
// exercise real configuration loading, dispatch and transport boundaries.
func TestSSHConfigurationIntentPolicy(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  Config
		want bool
	}{
		{"empty", Config{}, false},
		{"default_port", Config{SSHPort: 22}, false},
		{"custom_port_only", Config{SSHPort: 2222}, false},
		{"host_only", Config{SSHHost: "router.lan"}, true},
		{"blank_host_is_intent", Config{SSHHost: " \t"}, true},
		{"user_only", Config{SSHUser: "operator"}, true},
		{"password_only", Config{SSHPassword: "test-password"}, true},
		{"key_only", Config{SSHKeyPath: "key"}, true},
		{"known_hosts_only", Config{SSHKnownHosts: "known_hosts"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.sshConfigured(); got != tt.want {
				t.Fatalf("SSH intent=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestSSHBackendSelectionPolicy(t *testing.T) {
	for _, tt := range []struct {
		name   string
		server *Server
		want   bool
	}{
		{"local", &Server{}, false},
		{"configured", &Server{cfg: Config{SSHUser: "operator"}}, true},
		{"client_present", &Server{sshClient: new(sshexec.Client)}, true},
		{"initialization_failed", &Server{sshInitErr: errors.New("test initialization failure")}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.server.usesSSH(); got != tt.want {
				t.Fatalf("SSH backend=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestSSHRequestPolicy(t *testing.T) {
	initErr := errors.New("test host-key initialization failure")
	ready := new(sshexec.Client) // No connection or runtime is created.
	for _, tt := range []struct {
		name   string
		server *Server
		req    shell.Request
		want   string
	}{
		{"local_command", &Server{}, shell.Request{Cmd: "true"}, ""},
		{"local_native", &Server{}, shell.Request{Argv: []string{"true"}, Stdin: "data"}, ""},
		{"local_background", &Server{}, shell.Request{Background: true}, ""},
		{"remote_command", &Server{sshClient: ready}, shell.Request{Cmd: "true"}, ""},
		{"configured_without_client", &Server{cfg: Config{SSHHost: "router.lan"}}, shell.Request{}, "local execution is disabled"},
		{"init_failure", &Server{sshInitErr: initErr}, shell.Request{}, "test host-key initialization failure"},
		{"init_failure_overrides_client", &Server{sshClient: ready, sshInitErr: initErr}, shell.Request{}, "local execution is disabled"},
		{"remote_argv", &Server{sshClient: ready}, shell.Request{Argv: []string{"true"}}, "native argv and stdin"},
		{"remote_empty_argv", &Server{sshClient: ready}, shell.Request{Argv: []string{}}, "native argv and stdin"},
		{"remote_stdin", &Server{sshClient: ready}, shell.Request{Stdin: "data"}, "native argv and stdin"},
		{"remote_background", &Server{sshClient: ready}, shell.Request{Background: true}, "background execution"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.server.sshBackendError(tt.req)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected rejection: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("rejection=%v, want %q", err, tt.want)
			}
			if tt.server.sshInitErr != nil && !errors.Is(err, initErr) {
				t.Fatalf("initialization error cause lost: %v", err)
			}
		})
	}
}

func TestSSHExitEventPolicy(t *testing.T) {
	for _, tt := range []struct {
		name string
		in   map[string]any
		want shell.Result
	}{
		{"success", map[string]any{"code": 0}, shell.Result{ReturnCode: 0}},
		{"remote_exit", map[string]any{"code": 17}, shell.Result{ReturnCode: 17}},
		{"connection_failure", map[string]any{"code": -1, "error": "host key mismatch"}, shell.Result{ReturnCode: -1, Error: "host key mismatch"}},
		{"timeout", map[string]any{"code": 124, "error": "deadline exceeded", "timed_out": true}, shell.Result{ReturnCode: 124, Error: "deadline exceeded", TimedOut: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, event := sshExitEvent(tt.in)
			if result.ReturnCode != tt.want.ReturnCode || result.Error != tt.want.Error || result.TimedOut != tt.want.TimedOut {
				t.Fatalf("result=%+v, want %+v", result, tt.want)
			}
			if event.Type != "exit" || event.ReturnCode != tt.want.ReturnCode || event.Error != tt.want.Error || event.TimedOut != tt.want.TimedOut {
				t.Fatalf("terminal event lost outcome: %+v", event)
			}
			var serialized shell.Result
			if err := json.Unmarshal([]byte(event.Data), &serialized); err != nil {
				t.Fatal(err)
			}
			if serialized.ReturnCode != tt.want.ReturnCode || serialized.Error != tt.want.Error || serialized.TimedOut != tt.want.TimedOut {
				t.Fatalf("serialized event lost outcome: %+v", serialized)
			}
		})
	}
}
