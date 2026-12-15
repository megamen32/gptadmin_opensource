package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOperationRegistryRejectsDriftAndDeniesOtherTargets(t *testing.T) {
	server := New(Config{CtlToken: "ctl", ConfigDir: t.TempDir()})
	t.Cleanup(func() { _ = server.Close() })
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	request.Header.Set("Authorization", "Bearer ctl")
	operations := server.visibleOperations(request, "control:hub")
	if len(operations) != 3 || operations[0].ID != "instruction_sets.get" || operations[1].ID != "instruction_sets.list" || operations[2].ID != "instruction_sets.default" || len(operationRegistry) != 7 || operationRegistry[3].ID != "client_access.get" || operationRegistry[4].ID != "access_clients.list" || operationRegistry[5].ID != "access_profiles.list" || operationRegistry[6].ID != "access_profiles.get" {
		t.Fatalf("unexpected operation registry: %#v", operations)
	}
	if got := server.visibleOperations(request, "control:other-machine"); len(got) != 0 {
		t.Fatalf("local operation exposed as remote: %#v", got)
	}
	if got := server.executeRegisteredOperation(request, "unknown", "x"); got.Status != http.StatusNotImplemented {
		t.Fatalf("unknown operation was not refused: %#v", got)
	}
	profile := AccessProfile{ID: "denied", AccessMode: accessModeFull, AllowedTargets: []string{"control:hub"}, AllowedTools: []string{"control_catalog"}}
	if got := server.visibleOperations(requestWithAccessProfile(request, profile), "control:hub"); len(got) != 0 {
		t.Fatalf("profile without business permission saw operation: %#v", got)
	}
	if got := server.executeRegisteredOperation(requestWithAccessProfile(request, profile), "instruction_sets.get", "fixture"); got.Status != http.StatusForbidden {
		t.Fatalf("profile without business permission executed operation: %#v", got)
	}
	profile.AllowedTargets = []string{"hub"}
	profile.AllowedTools = []string{"instruction_sets"}
	profile.ToolRules = []AccessToolRule{{Target: "hub", Tool: "instruction_sets", Actions: []string{"get"}}}
	reader := requestWithAccessProfile(request, profile)
	if got := server.executeRegisteredOperation(reader, "instruction_sets.list", ""); got.Status != http.StatusForbidden || got.Sets != nil {
		t.Fatal("get-only profile gained collection access")
	}
}
