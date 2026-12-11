package supervisor

import (
	"reflect"
	"strings"
	"testing"
)

func protectedEnvironmentTestAgent() Agent {
	return Agent{Ref: "router", Command: "/usr/bin/shellmcp", Args: []string{"--stdio"}, Cwd: "/var/lib/router", User: "operator", Transport: "stdio", Env: map[string]string{"SSH_HOST": "192.0.2.1", "SSH_USER": "root"}, Enabled: true}
}
func TestProtectedEnvironmentBinding(t *testing.T) {
	a := protectedEnvironmentTestAgent()
	base, err := ProtectedEnvironmentBinding(a)
	if err != nil || len(base) != 64 {
		t.Fatalf("binding: %q %v", base, err)
	}
	for _, tt := range []struct {
		name    string
		edit    func(*Agent)
		same    bool
		invalid bool
	}{
		{"metadata", func(a *Agent) { a.Name = "new"; a.Enabled = false; a.EnvCredential = "opaque" }, true, false},
		{"ref", func(a *Agent) { a.Ref = "other" }, false, false},
		{"owner", func(a *Agent) { a.OwnerProfileID = "other" }, false, false},
		{"command", func(a *Agent) { a.Command = "/usr/bin/other" }, false, false},
		{"args", func(a *Agent) { a.Args = []string{"--different"} }, false, false},
		{"cwd", func(a *Agent) { a.Cwd = "/other" }, false, false},
		{"user", func(a *Agent) { a.User = "other" }, false, false},
		{"endpoint", func(a *Agent) { a.Env["SSH_HOST"] = "192.0.2.2" }, false, false},
		{"tool boundary", func(a *Agent) { a.ToolAllowlist = []string{"shell_exec"} }, false, false},
		{"relative executable", func(a *Agent) { a.Command = "shellmcp" }, false, true},
		{"dynamic public env", func(a *Agent) { a.Env["SSH_HOST"] = "$HOST" }, false, true},
		{"remote", func(a *Agent) { a.Transport = "sse"; a.URL = "https://example.test" }, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := cloneAgent(a)
			tt.edit(&b)
			got, err := ProtectedEnvironmentBinding(b)
			if (err != nil) != tt.invalid {
				t.Fatalf("error %v", err)
			}
			if !tt.invalid && (got == base) != tt.same {
				t.Fatal("incorrect binding equality")
			}
		})
	}
}
func TestValidateProtectedEnvironment(t *testing.T) {
	a := protectedEnvironmentTestAgent()
	for _, tt := range []struct {
		name   string
		values map[string]string
		bad    bool
	}{
		{"literal", map[string]string{"SSH_PASSWORD": "literal$HOME\nsecret"}, false},
		{"empty value", map[string]string{"SSH_PASSWORD": ""}, false},
		{"missing", nil, true},
		{"collision", map[string]string{"ssh_host": "elsewhere"}, true},
		{"invalid", map[string]string{"BAD=NAME": "x"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := cloneAgent(a)
			err := ValidateProtectedEnvironment(a, tt.values)
			if (err != nil) != tt.bad {
				t.Fatalf("error %v", err)
			}
			if !reflect.DeepEqual(before, a) {
				t.Fatal("definition mutated")
			}
			if err != nil && strings.Contains(err.Error(), "elsewhere") {
				t.Fatal("value leaked")
			}
		})
	}
}

func TestProtectedEnvironmentBindingNormalizesEmptyCollections(t *testing.T) {
	a := protectedEnvironmentTestAgent()
	a.Env = nil
	a.Args = nil
	a.ToolAllowlist = nil
	baseline, err := ProtectedEnvironmentBinding(a)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		edit func(*Agent)
	}{
		{"empty environment", func(a *Agent) { a.Env = map[string]string{} }},
		{"empty args", func(a *Agent) { a.Args = []string{} }},
		{"empty allowlist", func(a *Agent) { a.ToolAllowlist = []string{} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := a
			tt.edit(&b)
			got, err := ProtectedEnvironmentBinding(b)
			if err != nil || got != baseline {
				t.Fatalf("empty collection changed binding: %v", err)
			}
		})
	}
}
func TestProtectedEnvironmentSupervisorRequiresProtocolManager(t *testing.T) {
	a := protectedEnvironmentTestAgent()
	a.EnvCredential = "opaque"
	m := New([]Agent{a})
	if err := m.Start(a.Ref); err == nil {
		t.Fatal("unmanaged start accepted protected credential")
	}
	if err := m.InstallSystemdUnit(a, ""); err == nil {
		t.Fatal("unmanaged systemd export accepted")
	}
	if err := m.InstallLaunchdPlist(a, ""); err == nil {
		t.Fatal("unmanaged launchd export accepted")
	}
}
