package hub

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPManageProtectedEnvironmentRedaction(t *testing.T) {
	for _, values := range []any{map[string]string{"UNUSUAL": "literal$VALUE", "EMPTY": ""}, map[string]any{"UNUSUAL": "literal$VALUE", "EMPTY": ""}} {
		args := map[string]any{"action": "upsert", "config": map[string]any{"ref": "router", "protected_env": values}}
		secrets := mcpConfigHeaderSecretValues("mcp_manage", args)
		preview := shellArgumentsPreview(args, secrets)
		receipt := redactSecretValues("failure literal$VALUE", secrets).(string)
		if strings.Contains(preview, "literal$VALUE") || strings.Contains(receipt, "literal$VALUE") {
			t.Fatal("protected environment escaped receipt redaction")
		}
		encoded, _ := json.Marshal(args)
		if !strings.Contains(string(encoded), "literal$VALUE") {
			t.Fatal("redaction mutated executor payload")
		}
	}
	if got := mcpConfigHeaderSecretValues("other", map[string]any{"action": "upsert", "config": map[string]any{"protected_env": map[string]any{"VALUE": "secret"}}}); len(got) != 0 {
		t.Fatal("unrelated tool affected")
	}
}
