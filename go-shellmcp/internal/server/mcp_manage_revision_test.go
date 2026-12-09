package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func revisionTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "children.json")
	s := New(Config{MCPConfig: path, SpillDir: t.TempDir()})
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func revisionConfig(ref, suffix string) map[string]any {
	return map[string]any{"ref": ref, "url": "https://example.test/" + suffix, "enabled": true}
}

func revisionContent(t *testing.T, result map[string]any) map[string]any {
	t.Helper()
	content, ok := result["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("missing structured MCP result: %#v", result)
	}
	return content
}

func revisionOf(t *testing.T, s *Server, ref string) string {
	t.Helper()
	result, err := s.mcpManage(map[string]any{"action": "config", "ref": ref})
	if err != nil {
		t.Fatal(err)
	}
	value, _ := revisionContent(t, result)["config_revision"].(string)
	if len(value) != 64 || strings.ToLower(value) != value {
		t.Fatalf("missing opaque config revision: %q", value)
	}
	return value
}

func TestMCPManageRevisionCreateOnlyAndForeignPreservation(t *testing.T) {
	s, path := revisionTestServer(t)
	for _, ref := range []string{"foreign", "owned"} {
		if _, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": "absent", "config": revisionConfig(ref, "before")}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": "absent", "config": revisionConfig("owned", "after")}); err == nil {
		t.Fatal("create-only upsert replaced an existing child")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("conflicting write changed the persistent registry")
	}
	foreign, err := s.supervisor.Agent("foreign")
	if err != nil || foreign.URL != "https://example.test/before" {
		t.Fatal("foreign child changed")
	}
}

func TestMCPManageRevisionConditionalUpdateAndRemove(t *testing.T) {
	s, _ := revisionTestServer(t)
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": revisionConfig("owned", "before")}); err != nil {
		t.Fatal(err)
	}
	first := revisionOf(t, s, "owned")
	result, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": first, "config": revisionConfig("owned", "after")})
	if err != nil {
		t.Fatal(err)
	}
	second := revisionOf(t, s, "owned")
	if first == second || revisionContent(t, result)["config_revision"] != second {
		t.Fatal("successful change did not return its new revision")
	}
	for _, action := range []string{"upsert", "remove"} {
		_, err = s.mcpManage(map[string]any{"action": action, "ref": "owned", "expected_revision": first, "config": revisionConfig("owned", "stale")})
		if err == nil {
			t.Fatalf("%s accepted a stale revision", action)
		}
		if revisionOf(t, s, "owned") != second {
			t.Fatal("conflict changed the current definition")
		}
	}
	if _, err = s.mcpManage(map[string]any{"action": "remove", "ref": "owned", "expected_revision": second}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.supervisor.Agent("owned"); err != supervisor.ErrUnknownRef {
		t.Fatalf("remove did not delete the exact revision: %v", err)
	}
}

func TestMCPManageRevisionIdempotentKeepsConnectionGeneration(t *testing.T) {
	s, path := revisionTestServer(t)
	args := map[string]any{"action": "upsert", "config": revisionConfig("owned", "same")}
	if _, err := s.mcpManage(args); err != nil {
		t.Fatal(err)
	}
	generation := s.childMCP.Generation("owned")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.mcpManage(args)
	if err != nil {
		t.Fatal(err)
	}
	if s.childMCP.Generation("owned") != generation {
		t.Fatal("identical upsert closed the child connection")
	}
	if revisionContent(t, result)["unchanged"] != true {
		t.Fatal("identical upsert was not reported unchanged")
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("identical upsert unnecessarily replaced the persistent registry")
	}
}

func TestMCPManageRevisionSameRefRace(t *testing.T) {
	s, _ := revisionTestServer(t)
	start := make(chan struct{})
	errors := make(chan error, 2)
	var group sync.WaitGroup
	for _, suffix := range []string{"one", "two"} {
		group.Add(1)
		go func(suffix string) {
			defer group.Done()
			<-start
			_, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": "absent", "config": revisionConfig("owned", suffix)})
			errors <- err
		}(suffix)
	}
	close(start)
	group.Wait()
	close(errors)
	success := 0
	for err := range errors {
		if err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("concurrent create-only writes succeeded %d times, want one", success)
	}
	if len(s.supervisor.Agents()) != 1 {
		t.Fatal("race corrupted registry")
	}
}

func TestMCPManageRevisionPersistenceFailureRestoresState(t *testing.T) {
	s, path := revisionTestServer(t)
	for _, ref := range []string{"owned", "foreign"} {
		if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": revisionConfig(ref, "before")}); err != nil {
			t.Fatal(err)
		}
	}
	revision := revisionOf(t, s, "owned")
	generation := s.childMCP.Generation("owned")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"upsert", "remove"} {
		if _, err := s.mcpManage(map[string]any{"action": action, "ref": "owned", "expected_revision": revision, "config": revisionConfig("owned", "after")}); err == nil {
			t.Fatalf("%s ignored real filesystem persistence failure", action)
		}
		if revisionOf(t, s, "owned") != revision || s.childMCP.Generation("owned") != generation {
			t.Fatal("failed persistence changed the registry or connection")
		}
	}
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": "absent", "config": revisionConfig("new", "after")}); err == nil {
		t.Fatal("create ignored persistence failure")
	}
	if _, err := s.supervisor.Agent("new"); err != supervisor.ErrUnknownRef {
		t.Fatal("failed create remained in memory")
	}
	if len(s.supervisor.Agents()) != 2 {
		t.Fatal("persistence failure lost a foreign child")
	}
}

func TestMCPManageRevisionInvalidFailsBeforeMutation(t *testing.T) {
	s, _ := revisionTestServer(t)
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": revisionConfig("owned", "before")}); err != nil {
		t.Fatal(err)
	}
	generation := s.childMCP.Generation("owned")
	for _, value := range []any{"", "unknown", strings.Repeat("A", 64), nil, 12} {
		for _, action := range []string{"upsert", "remove"} {
			if _, err := s.mcpManage(map[string]any{"action": action, "ref": "owned", "expected_revision": value, "config": revisionConfig("owned", "after")}); err == nil {
				t.Fatalf("%s accepted invalid expected revision of type %T", action, value)
			}
		}
	}
	if s.childMCP.Generation("owned") != generation {
		t.Fatal("invalid revision changed the connection")
	}
}

func TestMCPManageRevisionExposedWithoutSecretsOrEnvironment(t *testing.T) {
	s, _ := revisionTestServer(t)
	config := revisionConfig("owned", "before")
	config["headers"] = map[string]any{"Authorization": "Bearer unit-only-secret", "X-Resolved": "${REVISION_UNIT_ENV}"}
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": config}); err != nil {
		t.Fatal(err)
	}
	revision := revisionOf(t, s, "owned")
	t.Setenv("REVISION_UNIT_ENV", "changed-runtime-value")
	for _, action := range []string{"list", "status", "config"} {
		result, err := s.mcpManage(map[string]any{"action": action, "ref": "owned"})
		if err != nil {
			t.Fatal(err)
		}
		content := revisionContent(t, result)
		if action == "list" {
			content = content["agents"].([]map[string]any)[0]
		}
		if content["config_revision"] != revision {
			t.Fatalf("%s did not expose the configuration revision", action)
		}
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "unit-only-secret") {
			t.Fatalf("%s leaked a header", action)
		}
	}
}
