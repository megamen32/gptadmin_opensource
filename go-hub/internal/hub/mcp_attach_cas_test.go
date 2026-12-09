package hub

import (
	"reflect"
	"testing"
)

func TestMCPAttachConditionalArgs(t *testing.T) {
	tests := []struct {
		name        string
		agents      []map[string]any
		conditional bool
		want        string
		wantErr     bool
	}{
		{name: "create", agents: []map[string]any{}, conditional: true, want: "absent"},
		{name: "other ref", agents: []map[string]any{{"ref": "other", "config_revision": "foreign"}}, conditional: true, want: "absent"},
		{name: "replace exact revision", agents: []map[string]any{{"ref": "sample", "config_revision": "current"}}, conditional: true, want: "current"},
		{name: "old executor", agents: []map[string]any{}, wantErr: true},
		{name: "missing snapshot", conditional: true, wantErr: true},
		{name: "missing revision", agents: []map[string]any{{"ref": "sample"}}, conditional: true, wantErr: true},
		{name: "wrong revision type", agents: []map[string]any{{"ref": "sample", "config_revision": 7}}, conditional: true, wantErr: true},
		{name: "empty revision", agents: []map[string]any{{"ref": "sample", "config_revision": ""}}, conditional: true, wantErr: true},
		{name: "padded revision", agents: []map[string]any{{"ref": "sample", "config_revision": " current "}}, conditional: true, wantErr: true},
		{name: "invalid absence revision", agents: []map[string]any{{"ref": "sample", "config_revision": "absent"}}, conditional: true, wantErr: true},
		{name: "ambiguous ref", agents: []map[string]any{{"ref": "sample", "config_revision": "current"}, {"ref": "sample", "config_revision": "other"}}, conditional: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := map[string]any{"ref": "sample", "url": "https://example.test/mcp", "admin_attached": true}
			got, err := mcpAttachConditionalArgs(config, tt.agents, tt.conditional)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v; want error = %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if got != nil {
					t.Fatal("rejected update returned mutation arguments")
				}
				return
			}
			if got["action"] != "upsert" || got["expected_revision"] != tt.want || !reflect.DeepEqual(got["config"], config) {
				t.Fatalf("conditional mutation does not preserve snapshot: %#v", got)
			}
			if _, changed := config["expected_revision"]; changed {
				t.Fatal("revision was written inside config")
			}
		})
	}
}
