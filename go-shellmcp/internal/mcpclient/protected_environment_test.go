package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestProtectedStdioDecisions(t *testing.T) {
	agent := supervisor.Agent{Ref: "protected", Command: "/native/child", Transport: "stdio", Enabled: true, EnvCredential: "credential-id"}
	for _, tt := range []struct {
		name       string
		credential string
		resolver   bool
		want       bool
		wantErr    bool
	}{
		{"ordinary", "", false, false, false},
		{"missing resolver", "credential-id", false, false, true},
		{"protected", "credential-id", true, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			candidate := agent
			candidate.EnvCredential = tt.credential
			required, err := protectedStdioRequirement(candidate, tt.resolver)
			if required != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("required=%v error=%v", required, err)
			}
		})
	}
	for _, tt := range []struct {
		name   string
		values map[string]string
		valid  bool
	}{
		{"nil", nil, false},
		{"literal", map[string]string{"SSH_PASSWORD": "literal-$HOME"}, true},
		{"empty value", map[string]string{"EMPTY": ""}, true},
		{"invalid value", map[string]string{"SSH_PASSWORD": "secret\x00"}, false},
		{"invalid name", map[string]string{"BAD-NAME": "secret"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validatedProtectedStdioEnvironment(agent, tt.values)
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v error=%v", tt.valid, err)
			}
			if err == nil {
				for key := range got {
					got[key] = "changed"
					if tt.values[key] == "changed" {
						t.Fatal("returned the resolver-owned map")
					}
				}
			}
		})
	}
	dynamic := agent
	dynamic.Env = map[string]string{"SSH_HOST": "$DYNAMIC_HOST"}
	if _, err := protectedStdioRequirement(dynamic, true); err == nil {
		t.Fatal("dynamic public environment bypassed binding validation")
	}
	ordinary := agent
	ordinary.EnvCredential = ""
	if values, err := validatedProtectedStdioEnvironment(ordinary, nil); err != nil || values != nil {
		t.Fatal("ordinary stdio behavior changed")
	}
	if _, err := validatedProtectedStdioEnvironment(ordinary, map[string]string{"PASSWORD": "secret"}); err == nil {
		t.Fatal("unbound protected values were accepted")
	}
}

func TestProtectedStdioEnvironmentPlan(t *testing.T) {
	base := []string{"PATH=/bin", "SSH_HOST=ambient", "SSH_PASSWORD=ambient", "LD_PRELOAD=ambient", "HOME=/home/runtime"}
	got := protectedStdioParentEnvironment(base)
	if !reflect.DeepEqual(got, []string{"PATH=/bin", "HOME=/home/runtime"}) {
		t.Fatal("parent environment retained undeclared credentials or injection variables")
	}
	if len(base) != 5 {
		t.Fatal("parent filtering mutated its input")
	}
	values := map[string]string{"SSH_PASSWORD": "literal-$HOME", "EMPTY": ""}
	merged := mergeProtectedStdioEnvironment([]string{"PATH=/bin", "SSH_PASSWORD=old", "PUBLIC=ok"}, values)
	if !reflect.DeepEqual(merged, []string{"PATH=/bin", "PUBLIC=ok", "EMPTY=", "SSH_PASSWORD=literal-$HOME"}) {
		t.Fatal("literal merge did not replace ambient duplicates")
	}
	secrets := protectedStdioSecretValues(map[string]string{"A": "short", "B": "longer-secret", "C": ""})
	if !reflect.DeepEqual(secrets, []string{"longer-secret", "short"}) {
		t.Fatal("secret list was not stable, longest first, and nonempty")
	}
}

func TestProtectedStdioOutputDecisions(t *testing.T) {
	for _, tt := range []struct {
		name      string
		protected bool
		err       error
		want      error
	}{
		{"ordinary", false, context.Canceled, context.Canceled},
		{"canceled", true, context.Canceled, context.Canceled},
		{"deadline", true, context.DeadlineExceeded, context.DeadlineExceeded},
		{"success", true, nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := protectedStdioError(tt.err, tt.protected); got != tt.want {
				t.Fatalf("error identity changed: %v", got)
			}
		})
	}
	cause := errors.New("protocol echoed secret-sentinel")
	safe := protectedStdioError(cause, true)
	if safe == nil || strings.Contains(safe.Error(), "secret-sentinel") || errors.Unwrap(safe) != nil {
		t.Fatal("protected failure retained an unsafe cause")
	}
	original := map[string]any{"text": "echo secret-sentinel"}
	result, err := redactProtectedStdioOutput(original, cause, true, []string{"secret-sentinel"})
	if err == nil || result["text"] != "echo ***" || original["text"] != "echo secret-sentinel" {
		t.Fatal("protected output was not redacted without mutation")
	}
	result, err = redactProtectedStdioOutput(original, cause, false, nil)
	if result["text"] != original["text"] || err != cause {
		t.Fatal("ordinary output behavior changed")
	}
}

// A real child process exercises stdin/stdout and literal environment delivery.
// It is a local transport fixture, not evidence about the deployed SSH service.
func TestProtectedStdioFixtureProcess(t *testing.T) {
	if len(os.Args) < 4 || os.Args[len(os.Args)-3] != "protected-stdio-fixture" {
		return
	}
	defer os.Exit(0)
	marker, mode := os.Args[len(os.Args)-2], os.Args[len(os.Args)-1]
	snapshot, _ := json.Marshal(map[string]string{"password": os.Getenv("SSH_PASSWORD"), "ambient_host": os.Getenv("SSH_HOST"), "public": os.Getenv("PUBLIC_LITERAL")})
	if os.WriteFile(marker, snapshot, 0o600) != nil {
		os.Exit(2)
	}
	secret := os.Getenv("SSH_PASSWORD")
	decoder, encoder := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var request rpcRequest
		if decoder.Decode(&request) != nil {
			return
		}
		if request.Method == "notifications/initialized" {
			continue
		}
		if request.Method == "initialize" && mode == "initialize-error" ||
			request.Method == "tools/call" && mode == "rpc-error" {
			_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32000, "message": "echo " + secret}})
			continue
		}
		if request.Method == "tools/call" && mode == "stderr-error" {
			_, _ = os.Stderr.WriteString("diagnostic " + secret)
			_, _ = os.Stdout.WriteString("{")
			return
		}
		result := map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}, "echo": secret}
		if request.Method == "tools/call" {
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "echo " + secret}}}
		}
		_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}
}

func protectedStdioFixture(t *testing.T, mode string) (supervisor.Agent, string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "started.json")
	return supervisor.Agent{
		Ref: "protected-fixture", Transport: "stdio", Command: executable,
		Args: []string{"-test.run=^TestProtectedStdioFixtureProcess$", "--", "protected-stdio-fixture", marker, mode},
		Cwd:  dir, Enabled: true, EnvCredential: "synthetic-credential",
		Env: map[string]string{"PUBLIC_LITERAL": "visible"},
	}, marker
}

func TestProtectedStdioLiteralDeliveryAndCachedRedaction(t *testing.T) {
	t.Setenv("SSH_HOST", "ambient-must-not-be-inherited")
	t.Setenv("MCP_PROTECTED_EXPAND", "must-not-expand")
	const secret = "protected-$MCP_PROTECTED_EXPAND-literal"
	agent, marker := protectedStdioFixture(t, "success")
	original := maps.Clone(agent.Env)
	client := New()
	defer client.CloseAll()
	calls := 0
	client.SetProtectedEnvironment(func(candidate supervisor.Agent) (map[string]string, error) {
		calls++
		if candidate.EnvCredential != agent.EnvCredential || !maps.Equal(candidate.Env, original) {
			t.Fatal("resolver received a mutated definition")
		}
		return map[string]string{"SSH_PASSWORD": secret}, nil
	})
	for _, method := range []string{"initialize", "tools/call", "tools/call"} {
		result, err := client.Request(context.Background(), agent, method, map[string]any{"name": "echo"})
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(result)
		if strings.Contains(string(encoded), secret) {
			t.Fatal("cached protocol result exposed the protected value")
		}
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	var received map[string]string
	if json.Unmarshal(raw, &received) != nil || received["password"] != secret ||
		received["ambient_host"] != "" || received["public"] != "visible" {
		t.Fatal("real child received an altered secret or unbound environment")
	}
	if calls != 1 || !maps.Equal(agent.Env, original) {
		t.Fatal("resolver or immutable definition lifecycle changed")
	}
}

func TestProtectedStdioResolutionFailureNeverSpawns(t *testing.T) {
	for _, mode := range []string{"missing", "failed", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			agent, marker := protectedStdioFixture(t, "success")
			client := New()
			defer client.CloseAll()
			switch mode {
			case "failed":
				client.SetProtectedEnvironment(func(supervisor.Agent) (map[string]string, error) {
					return nil, errors.New("resolver-secret-sentinel")
				})
			case "invalid":
				client.SetProtectedEnvironment(func(supervisor.Agent) (map[string]string, error) {
					return map[string]string{"SSH_PASSWORD": "invalid\x00value"}, nil
				})
			}
			err := client.Start(context.Background(), agent)
			if err == nil || strings.Contains(err.Error(), "resolver-secret-sentinel") {
				t.Fatal("unsafe or successful credential failure")
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("failed credential resolution created a child")
			}
			if len(client.starting) != 0 || len(client.stdio) != 0 {
				t.Fatal("failed credential resolution retained a starting session")
			}
			for _, launch := range []func() (*stdioClient, error){
				func() (*stdioClient, error) { return startStdio(context.Background(), agent) },
				func() (*stdioClient, error) { return startStdioEnvironment(context.Background(), agent, []string{}) },
			} {
				if process, err := launch(); err == nil || process != nil {
					t.Fatal("unresolved compatibility wrapper created a child")
				}
			}
		})
	}
}

func TestProtectedStdioProtocolErrorsDoNotLeak(t *testing.T) {
	const secret = "protocol-secret-sentinel"
	for _, mode := range []string{"initialize-error", "rpc-error", "stderr-error"} {
		t.Run(mode, func(t *testing.T) {
			agent, _ := protectedStdioFixture(t, mode)
			client := New()
			defer client.CloseAll()
			client.SetProtectedEnvironment(func(supervisor.Agent) (map[string]string, error) {
				return map[string]string{"SSH_PASSWORD": secret}, nil
			})
			_, err := client.CallTool(context.Background(), agent, "echo", nil)
			if err == nil || strings.Contains(err.Error(), secret) || errors.Unwrap(err) != nil {
				t.Fatal("protected protocol error exposed child diagnostics")
			}
		})
	}
}

func TestProtectedStdioScopedResolverPropagation(t *testing.T) {
	agent := supervisor.Agent{Ref: "protected", Command: "/native/child", Transport: "stdio", Enabled: true, EnvCredential: "credential-id", Env: map[string]string{"PUBLIC": "literal"}}
	client := New()
	defer client.CloseAll()
	resolutions := 0
	client.SetProtectedEnvironment(func(candidate supervisor.Agent) (map[string]string, error) {
		resolutions++
		want, wantErr := supervisor.ProtectedEnvironmentBinding(agent)
		got, gotErr := supervisor.ProtectedEnvironmentBinding(candidate)
		if wantErr != nil || gotErr != nil || got != want {
			t.Fatal("scoped snapshot changed the credential binding")
		}
		return map[string]string{"SSH_PASSWORD": "literal-$HOME"}, nil
	})
	partition, effective, err := client.acquireScope(agent, strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer client.releaseScope(partition)
	values, err := partition.client.resolveProtectedStdioEnvironment(effective)
	if err != nil || values["SSH_PASSWORD"] != "literal-$HOME" || resolutions != 1 {
		t.Fatal("scoped child did not preserve the configured resolver")
	}
	if _, found := effective.Env["SSH_PASSWORD"]; found {
		t.Fatal("scoped definition retained a protected value")
	}
}

func TestProtectedStdioRetiredGenerationNeverResolves(t *testing.T) {
	agent := supervisor.Agent{Ref: "protected", Command: "/native/child", Transport: "stdio", Enabled: true, EnvCredential: "credential-id"}
	client := New()
	defer client.CloseAll()
	generation := client.rememberStdioGeneration(agent.Ref)
	if err := client.Close(agent.Ref); err != nil {
		t.Fatal(err)
	}
	resolved := false
	client.SetProtectedEnvironment(func(supervisor.Agent) (map[string]string, error) {
		resolved = true
		return map[string]string{"SSH_PASSWORD": "literal"}, nil
	})
	if process, err := client.getStdioForGeneration(context.Background(), agent, generation); err == nil || process != nil {
		t.Fatal("retired generation became active")
	}
	if resolved || len(client.starting) != 0 {
		t.Fatal("retired generation acquired credentials or reserved a session")
	}
}
