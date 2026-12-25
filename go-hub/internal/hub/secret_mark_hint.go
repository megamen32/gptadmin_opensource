package hub

// Callers that never read secret_hint from shell_exec (agents that use /mcp
// tools/call, code_mode and /mcp-relay/call) learn the mark rule here. The
// functions are pure: they take a masked result and return the result to send.

// markHintExcludedTools are the secret tools and the discovery tools, whose
// answers already explain marks or never show command output.
var markHintExcludedTools = map[string]bool{"secret_request": true, "secret_status": true, "schema": true, "discover": true}

// secretMarkHintForRPC adds the mark hint to the masked JSON-RPC response of a
// tools/call: one text content item, and structuredContent.secret_hint when
// structuredContent is an object. Other responses are returned unchanged.
func secretMarkHintForRPC(method, toolName string, masked any) any {
	if method != "tools/call" || markHintExcludedTools[toolName] {
		return masked
	}
	resp, ok := masked.(map[string]any)
	if !ok {
		return masked
	}
	result, ok := resp["result"].(map[string]any)
	if !ok {
		return masked
	}
	hinted, changed := addMarkHintToResult(result)
	if !changed {
		return masked
	}
	out := cloneMap(resp)
	out["result"] = hinted
	return out
}

// secretMarkHintForPlain adds a top-level secret_hint to a plain tool result
// (/mcp-relay/call) that shows a visible mark.
func secretMarkHintForPlain(toolName string, masked any) any {
	if markHintExcludedTools[toolName] || !outputHasVisibleMark(masked) {
		return masked
	}
	m, ok := masked.(map[string]any)
	if !ok {
		return masked
	}
	if _, already := m["secret_hint"]; already {
		return masked
	}
	out := cloneMap(m)
	out["secret_hint"] = secretMarkHint
	return out
}

// addMarkHintToResult returns the result with the hint added, and whether it changed.
// A result that already carries the hint is not changed.
func addMarkHintToResult(result map[string]any) (map[string]any, bool) {
	if !outputHasVisibleMark(result) {
		return result, false
	}
	content := contentItems(result)
	structured, isObject := result["structuredContent"].(map[string]any)
	if contentHasMarkHint(content) || isObject && structured["secret_hint"] != nil {
		return result, false
	}
	out := cloneMap(result)
	// Clients show structuredContent only when content is empty: a lone hint
	// there would hide the output.
	if len(content) > 0 || !isObject {
		out["content"] = append(append([]any{}, content...), map[string]any{"type": "text", "text": secretMarkHint})
	}
	if isObject {
		withHint := cloneMap(structured)
		withHint["secret_hint"] = secretMarkHint
		out["structuredContent"] = withHint
	}
	return out, true
}

// contentItems returns the content list of a result as a slice of any.
func contentItems(result map[string]any) []any {
	switch typed := result["content"].(type) {
	case []any:
		return typed
	case []map[string]any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			out = append(out, item)
		}
		return out
	}
	return nil
}

func contentHasMarkHint(content []any) bool {
	for _, item := range content {
		if m, ok := item.(map[string]any); ok && m["text"] == secretMarkHint {
			return true
		}
	}
	return false
}

// withCodeModeSecretNotes keeps the secret_notes of a shell envelope with the
// object a code_mode script reads, so the script can return them.
func withCodeModeSecretNotes(response map[string]any, value any) any {
	notes := response["secret_notes"]
	object, isObject := value.(map[string]any)
	if notes == nil || !isObject {
		return value
	}
	out := cloneMap(object)
	out["secret_notes"] = notes
	return out
}
