package server

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func protectedRevisionConfig(ref, token string) map[string]any {
	return map[string]any{"ref": ref, "url": "https://example.test/mcp", "enabled": true,
		"admin_attached": true, "protected_headers": map[string]any{"Authorization": "Bearer " + token}}
}

func TestMCPManageProtectedRevisionAndNativePreservation(t *testing.T) {
	s, path := revisionTestServer(t)
	const firstToken = "synthetic-protected-first"
	const secondToken = "synthetic-protected-second"
	config := protectedRevisionConfig("protected", firstToken)
	created, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": "absent", "config": config})
	if err != nil {
		t.Fatal(err)
	}
	if revisionContent(t, created)["has_protected_headers"] != true {
		t.Fatal("upsert omitted safe protected-header marker")
	}
	agent, err := s.supervisor.Agent("protected")
	if err != nil || agent.HeaderCredential == "" || !agent.AdminAttached {
		t.Fatalf("protected definition not stored: %v", err)
	}
	firstID := agent.HeaderCredential
	firstRevision := revisionOf(t, s, "protected")
	firstGeneration := s.childMCP.Generation("protected")
	registryBefore, _ := os.Stat(path)
	registry, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(registry), firstToken) {
		t.Fatal("literal protected value reached the child registry")
	}

	for _, action := range []string{"list", "config", "status"} {
		result, err := s.mcpManage(map[string]any{"action": action, "ref": "protected"})
		if err != nil {
			t.Fatal(err)
		}
		content := revisionContent(t, result)
		if action == "list" {
			if content["admin_attach"] != true || content["conditional_updates"] != true {
				t.Fatal("conditional attachment capability not advertised")
			}
			content = content["agents"].([]map[string]any)[0]
		}
		if content["has_protected_headers"] != true {
			t.Fatalf("%s omitted safe protected-header marker", action)
		}
		encoded, _ := json.Marshal(result)
		if strings.Contains(string(encoded), firstID) || strings.Contains(string(encoded), firstToken) {
			t.Fatalf("%s exposed a credential or its ID", action)
		}
	}

	repeated, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": firstRevision, "config": config})
	if err != nil || revisionContent(t, repeated)["unchanged"] != true || revisionOf(t, s, "protected") != firstRevision || s.childMCP.Generation("protected") != firstGeneration {
		t.Fatalf("identical protected resupply was not a no-op: %v", err)
	}
	agent, _ = s.supervisor.Agent("protected")
	registryAfter, _ := os.Stat(path)
	if agent.HeaderCredential != firstID || !os.SameFile(registryBefore, registryAfter) {
		t.Fatal("identical resupply rotated credentials or rewrote the registry")
	}
	returned, err := s.oauthManager.Headers(firstID, agent.Ref, agent.URL)
	if err != nil {
		t.Fatal(err)
	}
	returned["Authorization"] = "mutated-copy"
	stored, err := s.oauthManager.Headers(firstID, agent.Ref, agent.URL)
	if err != nil || stored["Authorization"] != "Bearer "+firstToken {
		t.Fatal("protected header readback aliases vault state")
	}

	readback, _ := s.mcpManage(map[string]any{"action": "config", "ref": "protected"})
	encoded, _ := json.Marshal(revisionContent(t, readback)["agent"])
	var native map[string]any
	if err := json.Unmarshal(encoded, &native); err != nil {
		t.Fatal(err)
	}
	if _, exists := native["admin_attached"]; exists {
		t.Fatal("redacted native config must not imply a form replacement")
	}
	if _, exists := native["header_credential"]; exists {
		t.Fatal("redacted native config contains credential ID")
	}
	native["name"] = "updated through native API"
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": firstRevision, "config": native}); err != nil {
		t.Fatal(err)
	}
	agent, _ = s.supervisor.Agent("protected")
	if agent.HeaderCredential != firstID || !agent.AdminAttached {
		t.Fatal("native roundtrip dropped hidden authentication or literal-header policy")
	}
	currentRevision := revisionOf(t, s, "protected")
	currentGeneration := s.childMCP.Generation("protected")
	native["url"] = "https://example.test/another-path"
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": currentRevision, "config": native}); err == nil {
		t.Fatal("native retarget silently inherited or deleted hidden auth")
	}
	if revisionOf(t, s, "protected") != currentRevision || s.childMCP.Generation("protected") != currentGeneration {
		t.Fatal("refused retarget changed registry or connection generation")
	}

	rotation := protectedRevisionConfig("protected", secondToken)
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": firstRevision, "config": rotation}); err == nil {
		t.Fatal("stale protected-header rotation was accepted")
	}
	stored, err = s.oauthManager.Headers(firstID, agent.Ref, agent.URL)
	if err != nil || stored["Authorization"] != "Bearer "+firstToken || revisionOf(t, s, "protected") != currentRevision || s.childMCP.Generation("protected") != currentGeneration {
		t.Fatal("stale CAS lost old credentials or changed the connection")
	}
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": currentRevision, "config": rotation}); err != nil {
		t.Fatal(err)
	}
	agent, _ = s.supervisor.Agent("protected")
	if agent.HeaderCredential == firstID || revisionOf(t, s, "protected") == currentRevision {
		t.Fatal("credential rotation did not advance opaque configuration identity")
	}
	if _, err := s.oauthManager.Headers(firstID, agent.Ref, agent.URL); err == nil {
		t.Fatal("published rotation did not retire the previous credential")
	}
	secondID := agent.HeaderCredential
	currentRevision = revisionOf(t, s, "protected")
	currentGeneration = s.childMCP.Generation("protected")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": currentRevision, "config": config}); err == nil {
		t.Fatal("protected rotation ignored real registry persistence failure")
	}
	agent, _ = s.supervisor.Agent("protected")
	stored, err = s.oauthManager.Headers(secondID, agent.Ref, agent.URL)
	if err != nil || agent.HeaderCredential != secondID || stored["Authorization"] != "Bearer "+secondToken || s.childMCP.Generation("protected") != currentGeneration {
		t.Fatal("failed persistence damaged accepted credentials or session generation")
	}
}

func TestMCPManageProtectedPreservesOriginalFormGuard(t *testing.T) {
	s, _ := revisionTestServer(t)
	for _, owner := range []string{"", "owner-private"} {
		ref := "native" + owner
		config := revisionConfig(ref, "before")
		if owner != "" {
			config["owner_profile_id"] = owner
		}
		if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": config}); err != nil {
			t.Fatal(err)
		}
		revision := revisionOf(t, s, ref)
		if _, err := s.mcpManage(map[string]any{"action": "upsert", "expected_revision": revision, "config": protectedRevisionConfig(ref, "replacement")}); err == nil {
			t.Fatal("form replaced a non-form-managed definition")
		}
		if revisionOf(t, s, ref) != revision {
			t.Fatal("form refusal mutated native definition")
		}
	}
}
