package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExecWireDefaultOmitsDiagnosticsButVerboseKeepsThem(t *testing.T) {
	s, _ := codeModeFixture(t)
	defer s.Close()
	call := func(verbose bool) ([]byte, map[string]any) {
		t.Helper()
		args := map[string]any{"code": "await mcp.call('hub','settings_schema',{});return {stdout:'ok'};", "verbose": verbose}
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "exec", "arguments": args}})
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer ctl")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		var decoded map[string]any
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &decoded) != nil {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		return w.Body.Bytes(), mapValue(mapValue(decoded["result"])["structuredContent"])
	}
	compactWire, compact := call(false)
	fullWire, full := call(true)
	if mapValue(compact["result"])["stdout"] != "ok" || compact["status"] != "completed" || compact["calls"] == nil {
		t.Fatalf("business contract: %v", compact)
	}
	if _, ok := compact["tool_calls"]; ok {
		t.Fatalf("default exposes diagnostic tool trace: %v", compact)
	}
	if full["tool_calls"] == nil || full["limits"] == nil || len(compactWire) >= len(fullWire) {
		t.Fatalf("verbose=%v sizes=%d/%d", full, len(compactWire), len(fullWire))
	}
	t.Logf("exec compact=%d verbose=%d bytes", len(compactWire), len(fullWire))
}

func TestOutputWireReceiptMeasurements(t *testing.T) {
	s, job := compactOutputFixture(t)
	defer s.Close()
	for _, tc := range []struct {
		name, tool, status string
		result             map[string]any
		failure            any
	}{
		{"short_shell", "shell_exec", "completed", map[string]any{"stdout": "ok", "returncode": 0, "duration_ms": 12}, nil},
		{"child_mcp", "mcp_call", "completed", map[string]any{"structuredContent": map[string]any{"answer": 42, "trace_id": "business"}}, nil},
		{"task_error", "shell_exec", "failed", map[string]any{"stdout": "partial", "stderr": "error", "returncode": 7}, "failed"},
		{"overflow", "shell_exec", "completed", map[string]any{"stdout": "tail", "returncode": 0, "_spilled": true, "stdout_path": "/synthetic/out", "stdout_bytes": 80000, "stdout_truncated": true}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job.ToolName, job.Status, job.Result, job.Error = tc.tool, tc.status, tc.result, tc.failure
			call := func(detail string) []byte {
				body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "job", "arguments": map[string]any{"id": job.ID, "detail": detail}}})
				req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer ctl")
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
				}
				return w.Body.Bytes()
			}
			compact, full := call("compact"), call("full")
			if !bytes.Contains(compact, []byte(tc.status)) {
				t.Fatal("status lost")
			}
			if tc.name == "child_mcp" && !bytes.Contains(compact, []byte("business")) {
				t.Fatal("child business content lost")
			}
			if tc.name == "task_error" && !bytes.Contains(compact, []byte("error")) {
				t.Fatal("error lost")
			}
			if tc.name == "overflow" && (!bytes.Contains(compact, []byte("truncated")) || !bytes.Contains(compact, []byte("gptadmin://task/"))) {
				t.Fatal("overflow continuation lost")
			}
			if len(compact) >= len(full) {
				t.Fatalf("compact=%d full=%d", len(compact), len(full))
			}
			t.Logf("%s compact=%d full=%d", strings.ToLower(tc.name), len(compact), len(full))
		})
	}
}

func TestCompactExecPresentationPreservesBusinessAndRecovery(t *testing.T) {
	for _, value := range []map[string]any{
		{"status": "completed", "calls": 1, "tool_calls": []any{"diagnostic"}, "result": map[string]any{"tool_calls": "business", "complete": false, "truncated": true, "resources": []any{"resource"}}},
		{"status": "failed", "calls": 1, "tool_calls": []any{"diagnostic"}, "error": map[string]any{"message": "failed", "receipt": map[string]any{"job_id": "recover"}}},
	} {
		out := mapValue(compactExecPresentation("exec", nil, value))
		if out["status"] == "completed" && (mapValue(out["result"])["tool_calls"] != "business" || mapValue(out["result"])["complete"] != false || mapValue(out["result"])["resources"] == nil) {
			t.Fatalf("business changed: %v", out)
		}
		if out["status"] == "failed" && mapValue(mapValue(out["error"])["receipt"])["job_id"] != "recover" {
			t.Fatalf("recovery lost: %v", out)
		}
		if mapValue(compactExecPresentation("exec", map[string]any{"verbose": true}, value))["tool_calls"] == nil {
			t.Fatal("verbose trace lost")
		}
	}
}
