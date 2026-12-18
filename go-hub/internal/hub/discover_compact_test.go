package hub

import "testing"

func discoveryFixture() map[string]any {
	return map[string]any{"servers": []any{
		map[string]any{"server_id": "shell:a", "status": "online", "name": "Shell: a"},
		map[string]any{"server_id": "shell:b", "status": "stale"},
		map[string]any{"server_id": "shell:c", "status": "awaiting_approval"},
		map[string]any{"server_id": "shell:d", "status": "failed"},
	}}
}

func TestCompactDiscoveryListsEveryStateWithMarks(t *testing.T) {
	out := compactDiscovery(discoveryFixture(), map[string]any{})
	rows := outputRows(out["servers"])
	if len(rows) != 4 {
		t.Fatalf("stale, failed and offline targets stay visible by default: %v", out["servers"])
	}
	states := map[string]bool{}
	for _, row := range rows {
		states[firstString(mapValue(row), "state")] = true
	}
	if !states["online"] || !states["stale"] || !states["failed"] || !states["awaiting_approval"] {
		t.Fatalf("every machine carries its state mark: %v", out["servers"])
	}
	pending, _ := out["pending_approvals"].([]string)
	if len(pending) != 1 || pending[0] != "shell:c" || out["approve_with"] == nil {
		t.Fatalf("devices waiting for approval must be named with the tool to use: %v", out)
	}
}

func TestCompactDiscoveryFullAndFilteredStayComplete(t *testing.T) {
	full := compactDiscovery(discoveryFixture(), map[string]any{"detail": "full"})
	if rows := outputRows(full["servers"]); len(rows) != 4 || full["not_listed"] != nil {
		t.Fatalf("detail=full must list every target: %v", full)
	}
	stale := compactDiscovery(discoveryFixture(), map[string]any{"status": "stale"})
	if rows := outputRows(stale["servers"]); len(rows) != 1 || stale["not_listed"] != nil {
		t.Fatalf("a status filter must list matching targets: %v", stale)
	}
}

func TestChildSearchUnreachableStatuses(t *testing.T) {
	for _, status := range []string{"failed", "stale", "offline", "awaiting_approval", " Failed "} {
		if !childSearchUnreachable(Agent{Status: status}) {
			t.Fatalf("%q must be treated as unreachable", status)
		}
	}
	if childSearchUnreachable(Agent{Status: "online"}) {
		t.Fatal("an online child must be refreshed")
	}
}
