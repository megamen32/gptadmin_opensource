package hub

import (
	"fmt"
	"strings"
)

// Output detail is presentation-only: never include it in execution arguments,
// idempotency fingerprints, persisted results, or audit records.
func validateToolOutputDetail(detail any) error {
	if detail == nil {
		return nil
	}
	if value, ok := detail.(string); ok && (value == "" || value == "compact" || value == "full") {
		return nil
	}
	return fmt.Errorf("detail must be compact or full")
}

func toolOutputDetailSchema() map[string]any {
	return map[string]any{"type": "string", "enum": []string{"compact", "full"}}
}

// Only the Hub-owned execution envelope is compacted; script return values are opaque.
func compactExecPresentation(name string, args map[string]any, value any) any {
	if (name != "exec" && name != "ro") || args["verbose"] == true {
		return value
	}
	result, ok := value.(map[string]any)
	if !ok || result["status"] != "completed" {
		return value
	}
	out := cloneMap(result)
	delete(out, "tool_calls")
	return out
}

func (s *Server) fullToolOutput(detail any) bool {
	if detail != nil && detail != "" {
		return detail == "full"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hubSettingBoolLocked("tool_output_verbose")
}

func (s *Server) formatToolOutput(raw map[string]any, tool string, detail any) map[string]any {
	if s.fullToolOutput(detail) {
		return raw
	}
	return compactToolOutput(raw, tool)
}

// Only use on a confirmed schema receipt: ordinary job data may also contain tools.
func (s *Server) formatSchemaJobOutput(raw map[string]any, detail any) map[string]any {
	if s.fullToolOutput(detail) {
		return fullSchemaEffects(raw)
	}
	return compactToolOutput(raw, "")
}

// Only reshape envelopes owned by GPTAdmin. Never recursively strip keys from
// an upstream tool's business data, errors, content blocks, or resource links.
func compactToolOutput(raw map[string]any, tool string) map[string]any {
	id, target := firstString(raw, "job_id"), firstString(raw, "server_id")
	if id == "" || target == "" || firstString(raw, "status") == "" {
		return raw
	}
	out := cloneMap(raw)
	for _, key := range []string{"server_id", "trace_id", "traceparent"} {
		delete(out, key)
	}
	if out["task_id"] == id {
		delete(out, "task_id")
	}
	if status := firstString(out, "status"); status == "running" || status == "queued" {
		delete(out, "background")
	}
	switch firstString(out, "message") {
	case "shell job queued", "shell job is still running", "MCP relay job is still running":
		delete(out, "message")
	}
	if !strings.HasPrefix(target, "shell:") {
		return out
	}
	response := mapValue(raw["response"])
	structured := mapValue(response["structuredContent"])
	// This is precisely the wrapper produced by shellJobResponse, not a generic
	// MCP result. The upstream result beneath it remains opaque except shell_exec.
	if firstString(structured, "server") != strings.TrimPrefix(target, "shell:") {
		return out
	}
	value, ok := structured["result"]
	if !ok {
		return out
	}
	delete(out, "response")
	out["result"] = value
	if resources, exists := structured["resources"]; exists {
		out["resources"] = resources
	}
	if tool != "shell_exec" {
		return out
	}
	result, ok := value.(map[string]any)
	if !ok {
		return out
	}
	result = cloneMap(result)
	delete(result, "cwd_effective")
	delete(result, "duration_ms")
	_, external := structured["resources"]
	for _, stream := range []string{"stdout", "stderr"} {
		if result[stream] == "" {
			delete(result, stream)
		}
		if !external && !truthyAny(result[stream+"_truncated"]) {
			delete(result, stream+"_bytes")
		}
		if result[stream+"_truncated"] == false {
			delete(result, stream+"_truncated")
		}
	}
	switch result["returncode"] {
	case 0, int64(0), float64(0):
		delete(result, "returncode")
	}
	// An unexpected payload key must never overwrite Hub status or recovery IDs.
	for key := range result {
		if _, conflict := out[key]; conflict {
			out["result"] = result
			return out
		}
	}
	delete(out, "result")
	for key, value := range result {
		out[key] = value
	}
	return out
}
