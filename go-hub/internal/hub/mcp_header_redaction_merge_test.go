package hub

import (
	"reflect"
	"testing"
)

func TestMCPHeaderSecretValuesCoverNativeAndFormMapTypes(t *testing.T) {
	args := map[string]any{
		"action": "upsert",
		"config": map[string]any{
			"headers": map[string]string{
				"X-Custom":      "ordinary-literal-synthetic",
				"Authorization": "Bearer vault-resolved-synthetic",
			},
			"protected_headers": map[string]any{
				"X-Unusual-Name": "protected-literal-synthetic",
				"authorization":  "  Bearer\tprotected-bare-synthetic",
				"unresolved":     map[string]any{"$secret": "opaque-reference"},
			},
		},
	}
	values := mcpConfigHeaderSecretValues("mcp_manage", args)
	got := make(map[string]bool)
	for _, value := range values {
		got[value] = true
	}
	for _, expected := range []string{
		"ordinary-literal-synthetic", "Bearer vault-resolved-synthetic", "vault-resolved-synthetic",
		"protected-literal-synthetic", "  Bearer\tprotected-bare-synthetic", "protected-bare-synthetic",
	} {
		if !got[expected] {
			t.Errorf("missing history/receipt redaction value %q", expected)
		}
	}
	if got["opaque-reference"] {
		t.Fatal("unresolved reference was treated as a credential value")
	}
	if values := mcpConfigHeaderSecretValues("other_tool", args); len(values) != 0 {
		t.Fatal("unrelated tool was scanned as an upsert")
	}
	args["action"] = "list"
	if values := mcpConfigHeaderSecretValues("mcp_manage", args); len(values) != 0 {
		t.Fatal("read-only list was scanned as an upsert")
	}
}

func TestMCPSecretUnionKeepsVaultLiteralAndAdminValuesWithoutAliasing(t *testing.T) {
	base := make([]string, 2, 8)
	copy(base, []string{"vault-raw-synthetic", "Bearer vault-raw-synthetic"})
	literal := []string{"header-file-synthetic", ""}
	form := []string{"protected-form-synthetic", "vault-raw-synthetic"}
	merged := mergeMCPSecretValues(base, literal, form)
	want := []string{"vault-raw-synthetic", "Bearer vault-raw-synthetic", "header-file-synthetic", "protected-form-synthetic"}
	if !reflect.DeepEqual(merged, want) {
		t.Fatalf("one caller's redaction context was lost: %v", merged)
	}
	merged[0] = "mutated"
	if base[0] != "vault-raw-synthetic" || literal[0] != "header-file-synthetic" || form[0] != "protected-form-synthetic" {
		t.Fatal("combined redaction values alias caller-owned context")
	}
}
