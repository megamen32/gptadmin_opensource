package hub

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestExecOutputBudgetSettingsAndPerCallPrecedence(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	if _, err := s.applyHubSettingsLocked(map[string]any{"exec_output_default_bytes": 70000, "exec_output_max_bytes": 150000}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args      map[string]any
		wantSaved bool
	}{
		{map[string]any{"code": "return 'x'.repeat(65000);"}, false},
		{map[string]any{"code": "return 'x'.repeat(80000);"}, true},
		{map[string]any{"code": "return 'x'.repeat(80000);", "max_output_bytes": 100000}, false},
	} {
		got, status := codeModeRun(t, s, r, tc.args)
		if status != 200 || truthy(mapValue(got["result"])["saved"]) != tc.wantSaved {
			t.Fatalf("args=%v status=%d result=%v", tc.args, status, got)
		}
	}
	if _, status := codeModeRun(t, s, r, map[string]any{"code": "return 1", "max_output_bytes": 150001}); status == 200 {
		t.Fatal("ceiling ignored")
	}
	if _, status := codeModeRun(t, s, r, map[string]any{"code": "return 1", "max_output_bytes": 70000.5}); status == 200 {
		t.Fatal("fractional request accepted")
	}
	if _, err := validateHubSettingValue("exec_output_default_bytes", -1); err == nil {
		t.Fatal("invalid setting accepted")
	}
	for _, value := range []any{70000.5, "70000", true} {
		if _, err := validateHubSettingValue("exec_output_default_bytes", value); err == nil {
			t.Fatalf("non-integer setting accepted: %v", value)
		}
	}
	if _, err := s.applyHubSettingsLocked(map[string]any{"exec_output_default_bytes": 140000, "exec_output_max_bytes": 130000}); err == nil {
		t.Fatal("invalid precedence accepted")
	}
}

func TestContentBudgetSettingsEnforced(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	_, err := s.applyHubSettingsLocked(map[string]any{"content_source_max_bytes": 2048, "content_total_max_bytes": 4096, "content_max_sources": 2, "content_ttl_seconds": 3600})
	if err != nil {
		t.Fatal(err)
	}
	store, err := s.contentStoreForExec()
	if err != nil {
		t.Fatal(err)
	}
	principal := operationPrincipal(r)
	if _, err = store.SaveFormatted(principal, "sample", "test", "text", string(make([]byte, 2049))); err == nil {
		t.Fatal("source limit ignored")
	}
	if _, err = store.SaveFormatted(principal, "sample", "test", "text", "ok"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.applyHubSettingsLocked(map[string]any{"content_ttl_seconds": 1800}); err != nil {
		t.Fatal(err)
	}
	state, status := s.callHubTool("settings_get", nil)
	if status != 200 || intFromAny(mapValue(state["effective_output_limits"])["content_ttl_seconds"]) != 3600 {
		t.Fatalf("running limit missing: %v", state)
	}
	if _, err = s.applyHubSettingsLocked(map[string]any{"content_source_max_bytes": 5000, "content_total_max_bytes": 4096}); err == nil {
		t.Fatal("source greater than total accepted")
	}
}

func TestReceiptBudgetSettings(t *testing.T) {
	s, _ := codeModeFixture(t)
	defer s.Close()
	if _, err := s.applyHubSettingsLocked(map[string]any{"receipt_result_max_bytes": 1024, "receipt_string_max_bytes": 512, "receipt_spill_preview_bytes": 128}); err != nil {
		t.Fatal(err)
	}
	value := map[string]any{"value": strings.Repeat("x", 600)}
	got := compactPersistedOutputWithLimits(value, 512, 128)
	if len(mapValue(got)["value"].(string)) >= 600 {
		t.Fatal("receipt string budget ignored")
	}
	if _, err := boundPersistedResultWithLimit(strings.Repeat("x", 1100), 1024); err != nil {
		t.Fatal(err)
	}
	if _, err := s.applyHubSettingsLocked(map[string]any{"receipt_result_max_bytes": 1024, "receipt_string_max_bytes": 2048}); err == nil {
		t.Fatal("oversized receipt string limit accepted")
	}
}

func TestReceiptStringBudgetKeepsUTF8(t *testing.T) {
	value := strings.Repeat("é", 20)
	got, ok := compactPersistedOutputWithLimits(value, 9, 3).(string)
	if !ok || !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8 output: %q", got)
	}
}

func TestOutputLimitDecisionFunctionsHaveNoEmbeddedBudgets(t *testing.T) {
	for path, names := range map[string]map[string]bool{
		"task_store.go": {"boundPersistedResultWithLimit": true, "boundPersistedMapResultWithLimit": true, "compactPersistedOutputWithLimits": true},
	} {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !names[fn.Name.Name] {
				continue
			}
			found++
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if literal, ok := n.(*ast.BasicLit); ok && literal.Kind == token.INT && literal.Value != "0" {
					t.Errorf("%s: embedded numeric limit %s", fn.Name.Name, literal.Value)
				}
				return true
			})
		}
		if found != len(names) {
			t.Fatalf("missing covered decision functions in %s", path)
		}
	}
}
