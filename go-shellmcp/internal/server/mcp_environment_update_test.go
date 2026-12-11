package server

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/oauth"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestProtectedEnvironmentInput(t *testing.T) {
	for _, tt := range []struct {
		name                string
		config              map[string]any
		present, clear, bad bool
	}{
		{"omission", map[string]any{}, false, false, false},
		{"literal", map[string]any{"protected_env": map[string]any{"SSH_PASSWORD": "$HOME\nsecret"}}, true, false, false},
		{"empty value", map[string]any{"protected_env": map[string]any{"VALUE": ""}}, true, false, false},
		{"clear", map[string]any{"clear_protected_env": true}, false, true, false},
		{"null", map[string]any{"protected_env": nil}, true, false, true},
		{"empty", map[string]any{"protected_env": map[string]any{}}, true, false, true},
		{"forged", map[string]any{"env_credential": "opaque"}, false, false, true},
		{"ambiguous", map[string]any{"protected_env": map[string]any{"VALUE": "x"}, "clear_protected_env": true}, true, true, true},
		{"invalid clear", map[string]any{"clear_protected_env": "true"}, false, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseProtectedMCPEnvironmentInput(tt.config)
			if (err != nil) != tt.bad {
				t.Fatalf("error %v", err)
			}
			if err == nil && (got.Present != tt.present || got.Clear != tt.clear) {
				t.Fatalf("flags %+v", got)
			}
		})
	}
}
func TestProtectedEnvironmentManagePersistsAndFences(t *testing.T) {
	dir := t.TempDir()
	registry := filepath.Join(dir, "mcp.json")
	s := &Server{supervisor: supervisor.NewPersistent(nil, registry), childMCP: mcpclient.New(), oauthManager: oauth.New(oauth.StorePath(registry), "", nil)}
	defer s.childMCP.CloseAll()
	config := map[string]any{"ref": "router", "command": "/bin/true", "transport": "stdio", "env": map[string]any{"SSH_HOST": "192.0.2.1"}, "protected_env": map[string]any{"SSH_PASSWORD": "durable$VALUE"}}
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": config, "expected_revision": "absent"}); err != nil {
		t.Fatal(err)
	}
	a, err := s.supervisor.Agent("router")
	if err != nil || a.EnvCredential == "" {
		t.Fatalf("credential missing: %v", err)
	}
	binding, _ := supervisor.ProtectedEnvironmentBinding(a)
	reloaded := oauth.New(oauth.StorePath(registry), "", nil)
	values, err := reloaded.Environment(a.EnvCredential, a.Ref, binding)
	if err != nil || values["SSH_PASSWORD"] != "durable$VALUE" {
		t.Fatalf("reload: %v", err)
	}
	for _, action := range []string{"list", "config", "status"} {
		out, err := s.mcpManage(map[string]any{"action": action, "ref": "router"})
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(out)
		if strings.Contains(string(encoded), a.EnvCredential) || strings.Contains(string(encoded), "durable$VALUE") {
			t.Fatalf("%s leaked", action)
		}
		if !strings.Contains(string(encoded), "has_protected_env") {
			t.Fatalf("%s missing protected flag", action)
		}
	}
	delete(config, "protected_env")
	config["env"] = map[string]any{"SSH_HOST": "192.0.2.2"}
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": config}); err == nil {
		t.Fatal("retarget retained old credential")
	}
	current, _ := s.supervisor.Agent(a.Ref)
	if supervisor.ConfigRevision(current) != supervisor.ConfigRevision(a) {
		t.Fatal("failed retarget mutated registry")
	}
	config["protected_env"] = map[string]any{"SSH_PASSWORD": "replacement"}
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": config, "expected_revision": "absent"}); !errors.Is(err, supervisor.ErrConfigRevisionConflict) {
		t.Fatalf("expected conflict: %v", err)
	}
	config["env"] = map[string]any{"SSH_HOST": "192.0.2.1"}
	delete(config, "protected_env")
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": config}); err != nil {
		t.Fatal(err)
	}
	current, _ = s.supervisor.Agent(a.Ref)
	if current.EnvCredential != a.EnvCredential {
		t.Fatal("omission lost credential")
	}
	if _, err := s.mcpManage(map[string]any{"action": "remove", "ref": a.Ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.oauthManager.Environment(a.EnvCredential, a.Ref, binding); err == nil {
		t.Fatal("removed definition retained credential")
	}
}
func TestProtectedEnvironmentPostCommitCloseFailure(t *testing.T) {
	store := oauth.New(filepath.Join(t.TempDir(), "credentials.json"), "", nil)
	old, _ := store.StoreEnvironment("a", "old", map[string]string{"VALUE": "old"})
	previous := &protectedMCPEnvironmentIdentity{Ref: "a", Binding: "old", CredentialID: old}
	outcome, err := applyProtectedMCPEnvironmentUpdate(store, previous, protectedMCPEnvironmentIdentity{Ref: "a", Binding: "new"}, protectedMCPEnvironmentInput{Present: true, Values: map[string]string{"VALUE": "new"}}, func(string) (bool, error) { return true, nil }, func() error { return errors.New("close failed") })
	if err == nil || !outcome.Committed || !outcome.CleanupPending {
		t.Fatalf("accepted write lost cleanup state: %+v %v", outcome, err)
	}
	if _, err := store.Environment(old, "a", "old"); err != nil {
		t.Fatal("old credential retired before close")
	}
	if _, err := store.Environment(outcome.CredentialID, "a", "new"); err != nil {
		t.Fatal("new committed credential rolled back")
	}
}

func TestProtectedEnvironmentUpdatePlan(t *testing.T) {
	previous := &protectedMCPEnvironmentIdentity{Ref: "a", Binding: "bound", CredentialID: "old"}
	values := map[string]string{"VALUE": "$literal"}
	for _, tt := range []struct {
		name, binding string
		input         protectedMCPEnvironmentInput
		stored        map[string]string
		next          string
		stage, bad    bool
	}{
		{"retain", "bound", protectedMCPEnvironmentInput{}, nil, "old", false, false},
		{"retarget", "other", protectedMCPEnvironmentInput{}, nil, "", false, true},
		{"resupply", "bound", protectedMCPEnvironmentInput{Present: true, Values: values}, values, "old", false, false},
		{"rotate", "bound", protectedMCPEnvironmentInput{Present: true, Values: values}, nil, "", true, false},
		{"replace target", "other", protectedMCPEnvironmentInput{Present: true, Values: values}, values, "", true, false},
		{"clear", "other", protectedMCPEnvironmentInput{Clear: true}, nil, "", false, false},
		{"empty", "bound", protectedMCPEnvironmentInput{Present: true}, nil, "", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := planProtectedMCPEnvironmentUpdate(previous, protectedMCPEnvironmentIdentity{Ref: "a", Binding: tt.binding}, tt.input, tt.stored)
			if (err != nil) != tt.bad {
				t.Fatalf("error %v", err)
			}
			if err == nil && (plan.NextID != tt.next || plan.Stage != tt.stage) {
				t.Fatalf("plan %+v", plan)
			}
			if plan.Stage {
				plan.Values["VALUE"] = "mutated"
				if values["VALUE"] != "$literal" {
					t.Fatal("plan aliases caller values")
				}
			}
		})
	}
	if _, err := planProtectedMCPEnvironmentUpdate(previous, protectedMCPEnvironmentIdentity{Ref: "other"}, protectedMCPEnvironmentInput{}, nil); err == nil {
		t.Fatal("cross-ref update accepted")
	}
}
