package hub

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
)

func TestOperationInventoryDynamicSchemas(t *testing.T) {
	catalog := map[string][]map[string]any{}
	for id, agent := range virtualMCPDefinitions {
		catalog["optional:"+id] = virtualMCPTools(agent)
	}
	s, child := childSchemaFixture(t, t.TempDir())
	id := s.enqueueRelay(child.AgentID, "tools/list", nil)
	queued, _ := s.childSchemaJobForRequest(httptest.NewRequest("POST", "/mcp", nil), id)
	if queued["status"] != "queued" {
		t.Fatal("child discovery not queued")
	}
	finishChildSchema(t, s, id, map[string]any{"ref": "fixture-child", "tools": []any{
		map[string]any{"name": "inspect", "inputSchema": map[string]any{"type": "object"}},
		map[string]any{"name": "edit", "inputSchema": map[string]any{"type": "object"}},
	}})
	for profile, allowed := range map[string][]string{"reader": {"inspect"}, "editor": {"inspect", "edit"}} {
		r := requestWithAccessProfile(httptest.NewRequest("POST", "/mcp", nil), AccessProfile{
			ID: profile, AccessMode: "full", AllowedTargets: []string{child.AgentID},
			AllowedTools: append([]string{"schema", "job"}, allowed...),
		})
		result, _ := s.childSchemaJobForRequest(r, id)
		tools := searchChildToolMaps(mapValue(result["response"])["tools"])
		if len(tools) != len(allowed) || profile == "reader" && tools[0]["name"] != "inspect" {
			t.Fatalf("wrong filtered schema for %s", profile)
		}
		catalog["fixture:"+profile+":"+child.AgentID] = tools
	}
	if os.Getenv("PRINT_OPERATION_SCHEMAS") == "1" {
		if err := json.NewEncoder(os.Stdout).Encode(catalog); err != nil {
			t.Fatal(err)
		}
	}
}
