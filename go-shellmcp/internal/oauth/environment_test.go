package oauth

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateEnvironment(t *testing.T) {
	tests := []struct {
		name   string
		values map[string]string
		valid  bool
	}{
		{"nil map", nil, false},
		{"empty map", map[string]string{}, false},
		{"ordinary names", map[string]string{"SSH_PASSWORD": "literal", "_lower9": "ok"}, true},
		{"empty value", map[string]string{"EMPTY": ""}, true},
		{"literal expansion and newline", map[string]string{"PASSWORD": "$HOME $OTHER\nline"}, true},
		{"empty name", map[string]string{"": "secret-sentinel"}, false},
		{"leading digit", map[string]string{"1NAME": "secret-sentinel"}, false},
		{"punctuation", map[string]string{"BAD-NAME": "secret-sentinel"}, false},
		{"equals", map[string]string{"BAD=NAME": "secret-sentinel"}, false},
		{"non ASCII name", map[string]string{"N\u00c4ME": "secret-sentinel"}, false},
		{"NUL name", map[string]string{"BAD\x00NAME": "secret-sentinel"}, false},
		{"NUL value", map[string]string{"PASSWORD": "secret-sentinel\x00"}, false},
		{"invalid UTF8 value", map[string]string{"PASSWORD": "secret-sentinel\xff"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateEnvironment(tt.values)
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v, error=%v", tt.valid, err)
			}
			if err != nil && strings.Contains(err.Error(), "secret-sentinel") {
				t.Fatal("validation exposed a value")
			}
		})
	}
}

func TestEnvironmentPrerequisites(t *testing.T) {
	for _, tt := range []struct {
		path  string
		valid bool
	}{
		{"", false}, {" \t\n", false}, {"/private/state.json", true},
	} {
		if err := validateEnvironmentStore(tt.path); (err == nil) != tt.valid {
			t.Errorf("store valid=%v, error=%v", tt.valid, err)
		}
	}
	for _, tt := range []struct {
		ref, binding string
		valid        bool
	}{
		{"router", "opaque-digest", true},
		{"", "opaque-digest", false},
		{" \t", "opaque-digest", false},
		{"router", "", false},
		{"router", "\n ", false},
	} {
		if err := validateEnvironmentIdentity(tt.ref, tt.binding); (err == nil) != tt.valid {
			t.Errorf("identity valid=%v, error=%v", tt.valid, err)
		}
	}
}

func TestEnvironmentRecordDecisions(t *testing.T) {
	record := environmentCredential{Ref: "router", Binding: "binding", Values: map[string]string{"PASSWORD": "literal-$HOME"}}
	for _, tt := range []struct {
		name, id, ref, binding string
		record                 environmentCredential
		valid                  bool
	}{
		{"matching", "credential-id", "router", "binding", record, true},
		{"missing id", "missing", "router", "binding", record, false},
		{"empty id", "", "router", "binding", record, false},
		{"wrong ref", "credential-id", "other", "binding", record, false},
		{"wrong binding", "credential-id", "router", "other", record, false},
		{"empty identity", "credential-id", "", "", environmentCredential{}, false},
		{"missing values", "credential-id", "router", "binding", environmentCredential{Ref: "router", Binding: "binding"}, false},
		{"invalid stored values", "credential-id", "router", "binding", environmentCredential{Ref: "router", Binding: "binding", Values: map[string]string{"PASSWORD": "\x00"}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			entries := map[string]environmentCredential{"credential-id": tt.record}
			got, err := resolveEnvironmentCredential(entries, tt.id, tt.ref, tt.binding)
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v, error=%v", tt.valid, err)
			}
			if err != nil {
				if strings.Contains(err.Error(), "credential-id") || strings.Contains(err.Error(), "literal-$HOME") {
					t.Fatal("lookup exposed protected data")
				}
				return
			}
			if !maps.Equal(got, record.Values) {
				t.Fatal("lookup changed the literal values")
			}
			got["PASSWORD"] = "changed"
			if entries["credential-id"].Values["PASSWORD"] != "literal-$HOME" {
				t.Fatal("lookup returned mutable store data")
			}
		})
	}
}

func TestEnvironmentMutationPlans(t *testing.T) {
	old := environmentCredential{Ref: "old", Binding: "old-binding", Values: map[string]string{"PASSWORD": "old-value"}}
	added := environmentCredential{Ref: "new", Binding: "new-binding", Values: map[string]string{"PASSWORD": "new-value"}}
	for _, tt := range []struct {
		name    string
		entries map[string]environmentCredential
	}{
		{"initial", nil},
		{"addition", map[string]environmentCredential{"old-id": old}},
		{"replacement", map[string]environmentCredential{"new-id": old}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := len(tt.entries)
			next := stageEnvironmentCredential(tt.entries, "new-id", added)
			if next["new-id"].Ref != "new" || len(tt.entries) != before {
				t.Fatal("stage changed the original map")
			}
			if prior, ok := tt.entries["new-id"]; ok && prior.Ref != "old" {
				t.Fatal("stage replaced the original record")
			}
			next["new-id"].Values["PASSWORD"] = "changed"
			if added.Values["PASSWORD"] != "new-value" {
				t.Fatal("stage retained caller-owned values")
			}
		})
	}
	for _, tt := range []struct {
		name, id string
		changed  bool
	}{
		{"present", "old-id", true},
		{"absent", "missing", false},
		{"empty", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			entries := map[string]environmentCredential{"old-id": old}
			next, changed := retireEnvironmentCredential(entries, tt.id)
			if changed != tt.changed {
				t.Fatalf("changed=%v, want %v", changed, tt.changed)
			}
			if _, ok := entries["old-id"]; !ok {
				t.Fatal("retirement changed the original map")
			}
			if _, remains := next["old-id"]; remains == changed {
				t.Fatal("retirement returned the wrong map")
			}
		})
	}
}

func TestEnvironmentRejectsMemoryOnly(t *testing.T) {
	for _, path := range []string{"", " \t"} {
		m := New(path, "", nil)
		if id, err := m.StoreEnvironment("router", "binding", map[string]string{"PASSWORD": "value"}); err == nil || id != "" {
			t.Fatal("memory-only store accepted a protected environment")
		}
		if values, err := m.Environment("id", "router", "binding"); err == nil || values != nil {
			t.Fatal("memory-only lookup succeeded")
		}
		if err := m.RemoveEnvironment("id"); err == nil {
			t.Fatal("memory-only retirement succeeded")
		}
	}
}

func TestEnvironmentPersistenceReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp-oauth-state.json")
	first := New(path, "", nil)
	headerID, err := first.StoreHeaders("remote", "https://example.invalid/mcp", map[string]string{"Authorization": "header-sentinel"})
	if err != nil {
		t.Fatal(err)
	}
	input := map[string]string{"SSH_PASSWORD": "literal-$HOME $PASSWORD\nline", "EMPTY": ""}
	want := maps.Clone(input)
	id, err := first.StoreEnvironment("router", "binding", input)
	if err != nil || id == "" {
		t.Fatalf("store failed: %v", err)
	}
	input["SSH_PASSWORD"] = "caller-change"
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("credential file mode=%o", info.Mode().Perm())
	}
	reloaded := New(path, "", nil)
	got, err := reloaded.Environment(id, "router", "binding")
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("literal values did not survive reload: %v", err)
	}
	got["SSH_PASSWORD"] = "reader-change"
	got, err = reloaded.Environment(id, "router", "binding")
	if err != nil || !maps.Equal(got, want) {
		t.Fatal("readback changed stored values")
	}
	for _, query := range [][3]string{{"missing", "router", "binding"}, {id, "other", "binding"}, {id, "router", "other"}} {
		if values, lookupErr := reloaded.Environment(query[0], query[1], query[2]); lookupErr == nil || values != nil {
			t.Fatal("mismatched lookup returned credentials")
		}
	}
	if err := reloaded.RemoveEnvironment(id); err != nil {
		t.Fatal(err)
	}
	retired := New(path, "", nil)
	if values, err := retired.Environment(id, "router", "binding"); err == nil || values != nil {
		t.Fatal("retired credential survived reload")
	}
	headers, err := retired.Headers(headerID, "remote", "https://example.invalid/mcp")
	if err != nil || headers["Authorization"] != "header-sentinel" {
		t.Fatal("environment lifecycle changed existing headers")
	}
	for _, missing := range []string{"", "missing"} {
		if err := retired.RemoveEnvironment(missing); err != nil {
			t.Fatal(err)
		}
	}

	// A real rename failure must not publish the staged in-memory credential.
	keptID, err := retired.StoreEnvironment("router", "binding", want)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if failedID, err := retired.StoreEnvironment("router", "new-binding", want); err == nil || failedID != "" {
		t.Fatal("failed persistence accepted a staged credential")
	}
	if len(retired.state.Environments) != 1 {
		t.Fatal("failed persistence left a staged credential in memory")
	}
	if err := retired.RemoveEnvironment(keptID); err == nil {
		t.Fatal("failed retirement was reported as durable")
	}
	if got, err := retired.Environment(keptID, "router", "binding"); err != nil || !maps.Equal(got, want) {
		t.Fatal("failed retirement discarded the previous credential")
	}
	if values, err := New(path, "", nil).Environment(keptID, "router", "binding"); err == nil || values != nil {
		t.Fatal("invalid store was accepted")
	}
}
