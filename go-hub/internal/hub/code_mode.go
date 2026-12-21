package hub

// exec is the public sandbox entry. Scripts search the caller-visible
// catalog and call tools through the ordinary authorized dispatch path.

import (
	"encoding/json"
	"net/http"
)

// codeModeInputSchema is the published contract. Extra properties are refused
// so a typo fails loudly instead of silently disabling a budget.
func codeModeInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"check": map[string]any{
				"type": "object", "description": "Check a retained effect receipt without executing. Use alone.",
				"properties": map[string]any{"id": map[string]any{"type": "string", "minLength": 1, "maxLength": 256}},
				"required":   []string{"id"}, "additionalProperties": false,
			},
			"draft":        map[string]any{"type": "object", "description": "Opt in to a private scoped draft; supply literal strings separately.", "properties": map[string]any{"literals": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}}, "status": map[string]any{"type": "boolean"}}, "required": []string{"literals"}, "additionalProperties": false},
			"reuse":        map[string]any{"type": "object", "description": "Bind selected strings from an exact retained draft; never replays it.", "properties": map[string]any{"revision": map[string]any{"type": "string"}, "literals": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1}}, "required": []string{"revision", "literals"}, "additionalProperties": false},
			"draft_read":   map[string]any{"type": "object", "description": "Read a bounded excerpt from a private draft.", "properties": map[string]any{"revision": map[string]any{"type": "string"}, "offset": map[string]any{"type": "integer", "minimum": 0}, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 4096}}, "required": []string{"revision"}, "additionalProperties": false},
			"draft_delete": map[string]any{"type": "object", "properties": map[string]any{"revision": map[string]any{"type": "string"}}, "required": []string{"revision"}, "additionalProperties": false},
			"code": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   codeModeMaxCodeBytes,
				"description": "JavaScript: search({query,limit}).items; mcp.inspect(target,tool) for one exact inputSchema; await tools[target].tool(args) or call(target,tool,args). Arguments are validated before dispatch. Batch calls and return only needed fields. mcp.shell('shell:<host>',argv,{stdin:text}) avoids shell quoting; mcp.files.download(target,path) returns {url,size,sha256,curl} for large files. mcp.text.hex(s)/hexify(v) return [0-9a-f] hex so CSI-like byte runs in shell output or file text survive client-side output filters byte-exact; decode locally. Calls that outlive the short synchronous wait return status running with a handle and next_action. Use mcp.tasks.wait or mcp.job to read it, never resubmit. mcp.schema remains compatible. All calls retain caller permissions. No direct filesystem, environment, processes, network or timers.",
			},
			"call": map[string]any{
				"type":        "object",
				"description": "Single tool call: {target, tool, args}. Pass args as a JSON object. Use code for batches.",
				"properties": map[string]any{
					"target": map[string]any{"type": "string"},
					"tool":   map[string]any{"type": "string"},
					"args":   map[string]any{"type": "object", "additionalProperties": true},
				},
				"required":             []string{"target", "tool"},
				"additionalProperties": false,
			},
			"query":                   map[string]any{"type": "string", "description": "Rank chunks of an oversized result using these search terms (defaults to context)."},
			"context":                 map[string]any{"type": "string", "description": "Instruction context returned by search when required."},
			"verbose":                 map[string]any{"type": "boolean", "default": false, "description": "Include execution timings, limits, tool-call trace and empty logs. Default result is compact."},
			"include_partial_results": map[string]any{"type": "boolean", "default": false, "description": "On failure, include bounded redacted receipts for calls already completed; the failure still stops the run."},
			"timeout_ms": map[string]any{
				"type": "integer", "minimum": 100,
				"default":     int(codeModeDefaultTimeout / 1e6),
				"description": "Wall-clock budget for the whole run. Calls that outlive the short default wait return a handle. Explicit values are honored without an artificial ceiling.",
			},
			"max_calls": map[string]any{
				"type": "integer", "minimum": 1, "maximum": codeModeMaxCallsCeiling,
				"default":     codeModeDefaultMaxCalls,
				"description": "Maximum mcp.search + mcp.call invocations.",
			},
			"max_output_bytes": map[string]any{
				"type": "integer", "minimum": 256, "maximum": codeModeMaxOutBytes,
				"default":     codeModeDefaultOutBytes,
				"description": "Maximum combined serialized size of the returned value and console.log entries.",
			},
		},
		"description":          "Use code, call or check alone.",
		"additionalProperties": false,
	}
}

func readonlyExecInputSchema() map[string]any { return codeModeInputSchema() }

func codeModeOutputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"status":     map[string]any{"type": "string", "enum": []string{"completed", "running", "failed"}},
			"result":     map[string]any{"description": "Exactly the value the script returned."},
			"logs":       map[string]any{"type": "array", "items": map[string]any{"type": "array", "items": map[string]any{}}, "description": "Structured console.log arguments, included in the combined output budget."},
			"calls":      map[string]any{"type": "integer", "minimum": 0},
			"tool_calls": map[string]any{"type": "array", "description": "Called target/tool/status metadata without potentially sensitive arguments; only present when calls were made.", "items": map[string]any{"type": "object"}},
			"hints":      map[string]any{"type": "array", "description": "Contextual recovery hints for a failed run or a timed-out nested shell command.", "items": map[string]any{"type": "object"}},
			"elapsed_ms": map[string]any{"type": "integer", "minimum": 0},
			"limits": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"timeout_ms":       map[string]any{"type": "integer"},
					"max_calls":        map[string]any{"type": "integer"},
					"heap_bytes":       map[string]any{"type": "integer"},
					"max_output_bytes": map[string]any{"type": "integer"},
				},
				"additionalProperties": true,
			},
			"error": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code":              map[string]any{"type": "string"},
					"message":           map[string]any{"type": "string"},
					"calls_completed":   map[string]any{"type": "integer", "minimum": 0},
					"completed":         map[string]any{"type": "array", "description": "Opt-in bounded redacted receipts of calls completed before failure.", "items": map[string]any{"type": "object"}},
					"completed_omitted": map[string]any{"type": "integer", "minimum": 0},
				},
				"required": []string{"code", "message"},
			},
		},
		"required":             []string{"status", "calls"},
		"additionalProperties": true,
	}
}

// callCodeModeTool runs one script for an authenticated caller.
//
// code_mode is a hub tool, so the caller has already passed authorizeToolCall,
// approvalGate, boundedAutonomousGate, admission drain, idempotency and audit
// inside executeMCPTool before this runs. Each nested mcp.call repeats that
// same path with the same request, so no call can exceed the caller's rights.
func (s *Server) callCodeModeTool(r *http.Request, args map[string]any) (map[string]any, int) {
	return s.callCodeModeToolMode(r, args, false)
}

func (s *Server) callCodeModeToolMode(r *http.Request, args map[string]any, readonly bool) (map[string]any, int) {
	// code_mode is reachable from more than one caller (the execute facade, the
	// Hub bridge, a direct hub tool dispatch). Each nested call re-checks the
	// caller's policy, so the tool's own entry must also clear the caller's
	// target/tool authorization and read-only boundary before any script runs.
	if r != nil {
		entryTool := codeModeTool
		if readonly {
			entryTool = "ro"
		}
		if err := authorizeToolCall(r, "hub", entryTool); err != nil {
			return codeModeFailed("forbidden", err.Error(), 0), http.StatusForbidden
		}
	}
	if raw, exists := args["check"]; exists {
		query, ok := raw.(map[string]any)
		if !ok || r == nil || len(args) != 1 || validateMCPToolArguments(codeModeInputSchema(), args) != nil {
			return codeModeFailed("invalid_arguments", "check requires only a receipt id", 0), http.StatusBadRequest
		}
		if err := authorizeToolCall(r, "hub", "job"); err != nil {
			return codeModeFailed("forbidden", err.Error(), 0), http.StatusForbidden
		}
		outcome := s.verifyNativeEffectOutcome(r, query)
		return map[string]any{"status": "completed", "calls": 0, "result": map[string]any{"effect_outcome": outcome["effect_outcome"]}}, http.StatusOK
	}
	if args["draft"] != nil || args["reuse"] != nil || args["draft_read"] != nil || args["draft_delete"] != nil {
		if issue := validateMCPToolArguments(codeModeInputSchema(), args); issue != nil {
			return codeModeFailed("invalid_arguments", "invalid draft arguments", 0), http.StatusBadRequest
		}
	}
	if raw, exists := args["draft_delete"]; exists {
		query, ok := raw.(map[string]any)
		if readonly || r == nil || len(args) != 1 || !ok || len(query) != 1 {
			return codeModeFailed("forbidden", "draft deletion unavailable", 0), http.StatusForbidden
		}
		if err := s.deleteCodeDraft(r, firstString(query, "revision")); err != nil {
			return codeModeFailed("draft_unavailable", "draft unavailable", 0), http.StatusNotFound
		}
		return map[string]any{"status": "completed", "calls": 0, "result": map[string]any{"deleted": true}}, http.StatusOK
	}
	if raw, exists := args["draft_read"]; exists {
		if readonly || r == nil || len(args) != 1 {
			return codeModeFailed("forbidden", "draft read unavailable", 0), http.StatusForbidden
		}
		query, ok := raw.(map[string]any)
		if !ok {
			return codeModeFailed("invalid_arguments", "draft_read must be an object", 0), http.StatusBadRequest
		}
		s.mu.Lock()
		budget := s.hubSettingIntLocked("exec_output_default_bytes")
		s.mu.Unlock()
		maxExcerpt := (budget - 128) / 6
		if maxExcerpt < 1 {
			return codeModeFailed("output_too_large", "output budget is too small for a draft excerpt", 0), http.StatusTooManyRequests
		}
		draft, err := s.loadCodeDraft(r, firstString(query, "revision"))
		if err != nil {
			return codeModeFailed("draft_unavailable", "draft unavailable", 0), http.StatusNotFound
		}
		limit := intFromAny(query["limit"])
		if limit == 0 {
			limit = min(1024, maxExcerpt)
		}
		if limit > maxExcerpt {
			return codeModeFailed("invalid_arguments", "excerpt exceeds configured output budget", 0), http.StatusBadRequest
		}
		offset := intFromAny(query["offset"])
		excerpt, err := draftExcerpt(draft.Code, offset, limit)
		if err != nil {
			return codeModeFailed("invalid_arguments", err.Error(), 0), http.StatusBadRequest
		}
		return map[string]any{"status": "completed", "calls": 0, "result": map[string]any{"excerpt": excerpt, "offset": offset, "total_bytes": len(draft.Code)}}, http.StatusOK
	}
	code, codeErr := codeModeSource(args)
	if codeErr != "" {
		return codeModeFailed("invalid_arguments", codeErr, 0), http.StatusBadRequest
	}
	verbose, hasVerbose := args["verbose"].(bool)
	if _, present := args["verbose"]; present && !hasVerbose {
		return codeModeFailed("invalid_arguments", "verbose must be a boolean", 0), http.StatusBadRequest
	}
	includePartial, hasPartial := args["include_partial_results"].(bool)
	if _, present := args["include_partial_results"]; present && !hasPartial {
		return codeModeFailed("invalid_arguments", "include_partial_results must be a boolean", 0), http.StatusBadRequest
	}
	s.mu.Lock()
	defaultOutput, maximumOutput := s.hubSettingIntLocked("exec_output_default_bytes"), s.hubSettingIntLocked("exec_output_max_bytes")
	s.mu.Unlock()
	limits, err := resolveCodeModeLimitsWithOutput(args, defaultOutput, maximumOutput)
	if err != nil {
		return codeModeFailed("invalid_arguments", err.Error(), 0), http.StatusBadRequest
	}
	if r == nil {
		// No request means no caller identity. Fail closed instead of running a
		// script with a synthesized privileged context.
		return codeModeFailed("unauthenticated", "code_mode requires an authenticated caller", 0), http.StatusUnauthorized
	}
	if readonly && (args["draft"] != nil || args["reuse"] != nil || args["draft_read"] != nil) {
		return codeModeFailed("forbidden", "read-only execution cannot access drafts", 0), http.StatusForbidden
	}
	revision := ""
	retentionStatus := false
	if raw, exists := args["draft"]; exists {
		if args["reuse"] != nil || args["draft_read"] != nil {
			return codeModeFailed("invalid_arguments", "draft cannot be combined with reuse or draft_read", 0), http.StatusBadRequest
		}
		draft, ok := raw.(map[string]any)
		if !ok || len(draft) < 1 || len(draft) > 2 {
			return codeModeFailed("invalid_arguments", "draft requires literals", 0), http.StatusBadRequest
		}
		if rawStatus, exists := draft["status"]; exists {
			var valid bool
			retentionStatus, valid = rawStatus.(bool)
			if !valid {
				return codeModeFailed("invalid_arguments", "draft status must be boolean", 0), http.StatusBadRequest
			}
		}
		literals, err := draftBindings(draft["literals"])
		if err != nil {
			return codeModeFailed("invalid_arguments", err.Error(), 0), http.StatusBadRequest
		}
		expanded := draftExpanded(code, literals)
		if len(expanded) <= codeModeMaxCodeBytes {
			revision = s.saveCodeDraft(r, codeModeDraft{Code: code, Literals: literals})
		}
		code = expanded
	}
	if raw, exists := args["reuse"]; exists {
		reuse, ok := raw.(map[string]any)
		if !ok || len(reuse) != 2 {
			return codeModeFailed("invalid_arguments", "reuse requires revision and literals", 0), http.StatusBadRequest
		}
		draft, err := s.loadCodeDraft(r, firstString(reuse, "revision"))
		if err != nil {
			return codeModeFailed("draft_unavailable", err.Error(), 0), http.StatusNotFound
		}
		names, ok := reuse["literals"].([]any)
		if !ok || len(names) == 0 {
			return codeModeFailed("invalid_arguments", "reuse literals must be a nonempty array", 0), http.StatusBadRequest
		}
		selected := make(map[string]string, len(names))
		for _, rawName := range names {
			name, ok := rawName.(string)
			value, found := draft.Literals[name]
			_, duplicate := selected[name]
			if !ok || !found || duplicate || !draftIdentifier.MatchString(name) {
				return codeModeFailed("invalid_arguments", "literal unavailable or duplicated", 0), http.StatusBadRequest
			}
			selected[name] = value
		}
		code = draftExpanded(code, selected)
	}
	if readonly {
		r = requestWithReadOnlyExec(r)
	}
	run, runErr := s.runCodeMode(r.Context(), r, code, limits)
	if runErr != nil {
		failure := codeModeFailedWith(runErr.code, runErr.Error(), runErr.call, runErr.receipt)
		if retentionStatus {
			failure["retention"] = map[bool]string{true: "retained", false: "unavailable"}[revision != ""]
		}
		if revision != "" {
			failure["revision"] = revision
		}
		if includePartial && len(runErr.completed) > 0 {
			failure["error"].(map[string]any)["completed"] = runErr.completed
		}
		if includePartial && runErr.completedOmitted > 0 {
			failure["error"].(map[string]any)["completed_omitted"] = runErr.completedOmitted
		}
		inputs := append([]contextHintInput(nil), runErr.hintInputs...)
		if runErr.hintInput != nil {
			inputs = append(inputs, *runErr.hintInput)
		}
		if hints := s.contextHintsForRequest(r, inputs); len(hints) > 0 {
			failure["hints"] = hints
		}
		return failure, codeModeStatusFor(runErr.code)
	}
	// A successful Code Mode run should read like a tool result, not an
	// execution diagnostic dump. Keep full diagnostics via verbose:true.
	out := map[string]any{"status": "completed", "result": run.result, "calls": run.calls}
	if retentionStatus {
		out["retention"] = map[bool]string{true: "retained", false: "unavailable"}[revision != ""]
	}
	if len(run.toolCalls) > 0 {
		out["tool_calls"] = run.toolCalls
	}
	if len(run.logs) > 0 || verbose {
		out["logs"] = run.logs
	}
	if len(run.hintInputs) > 0 {
		if hints := s.contextHintsForRequest(r, run.hintInputs); len(hints) > 0 {
			out["hints"] = hints
		}
	}
	if verbose {
		out["elapsed_ms"] = run.elapsed.Milliseconds()
		out["limits"] = map[string]any{
			"timeout_ms":       run.limits.timeout.Milliseconds(),
			"max_calls":        run.limits.maxCalls,
			"heap_bytes":       run.limits.heap,
			"max_output_bytes": run.limits.maxOut,
		}
	}
	return out, http.StatusOK
}

func codeModeFailed(code, message string, calls int) map[string]any {
	return codeModeFailedWith(code, message, calls, nil)
}

// codeModeFailedWith keeps the original bounded receipt of the first
// non-completing call, so a pending approval id or a job id survives the failure
// and the caller can act on it instead of guessing.
func codeModeFailedWith(code, message string, calls int, receipt map[string]any) map[string]any {
	failure := map[string]any{
		"code":            code,
		"message":         message,
		"calls_completed": calls,
	}
	if receipt != nil {
		failure["receipt"] = receipt
		if retryable, ok := receipt["retryable"].(bool); ok {
			failure["retryable"] = retryable
		}
	}
	return map[string]any{
		"status": "failed",
		"calls":  calls,
		"error":  failure,
	}
}

// codeModeStatusFor keeps failures non-2xx so no caller can mistake a failed
// script for a completed one. A limit or policy stop is a client-visible budget
// condition (429), a bad request is 400, and a runtime fault is 500.
func codeModeStatusFor(code string) int {
	switch code {
	case "owner_unavailable":
		return http.StatusServiceUnavailable
	case "not_found":
		return http.StatusNotFound
	case "history_unavailable", "task_outcome_unknown":
		return http.StatusConflict
	case "invalid_arguments", "invalid_return", "unknown_tool":
		return http.StatusBadRequest
	case "recursive_call_denied", "capability_denied", "forbidden":
		return http.StatusForbidden
	case "timeout", "memory_limit", "stack_limit", "call_limit_exceeded", "busy", "output_too_large", "content_storage_limit":
		return http.StatusTooManyRequests
	case "unauthenticated", "reference_unavailable", "approval_required", "target_unavailable", "discover_unavailable", "schema_unavailable", "cancelled":
		return http.StatusForbidden
	case "run_stopped", "nonterminal":
		return http.StatusConflict
	case "script_error":
		return http.StatusBadRequest
	case "unavailable", "runtime_unavailable":
		return http.StatusInternalServerError
	default:
		return http.StatusInternalServerError
	}
}

// codeModeSource returns the script to run: the caller's code, or a one-call
// script built from call:{target,tool,args}. The JSON literal is a valid JS
// expression, so the caller never quotes or escapes anything.
func codeModeSource(args map[string]any) (string, string) {
	code := firstString(args, "code")
	raw, hasCall := args["call"]
	if !hasCall || raw == nil {
		if code == "" {
			return "", "code or call is required"
		}
		return code, ""
	}
	if code != "" {
		return "", "pass either code or call, not both"
	}
	call := mapValue(raw)
	if text, isText := raw.(string); isText {
		// A client with a stale tool schema may send the object as JSON text.
		_ = json.Unmarshal([]byte(text), &call)
	}
	target, tool := firstString(call, "target"), firstString(call, "tool")
	if target == "" || tool == "" {
		return "", "call needs target and tool"
	}
	callArgs := call["args"]
	if callArgs == nil {
		callArgs = map[string]any{}
	}
	if _, ok := callArgs.(map[string]any); !ok {
		return "", "call.args must be an object"
	}
	encoded, err := json.Marshal([]any{target, tool, callArgs})
	if err != nil {
		return "", "call cannot be encoded"
	}
	return "const [t,n,a]=" + string(encoded) + "; return await mcp.call(t,n,a);", ""
}
