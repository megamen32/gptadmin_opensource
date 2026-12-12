package hub

// catalogResultForVersion formats a successful result without changing its input.
// Callers must choose public only when every caller sees identical data.
func catalogResultForVersion(payload map[string]any, method string, modern bool, ttlMs int, scope string) map[string]any {
	out := cloneMap(payload)
	resultType, _ := out["resultType"].(string)
	if !modern {
		delete(out, "resultType")
		delete(out, "ttlMs")
		delete(out, "cacheScope")
		return out
	}
	if resultType != "" && resultType != "complete" {
		delete(out, "ttlMs")
		delete(out, "cacheScope")
		return out
	}
	out["resultType"] = "complete"
	switch method {
	case "server/discover", "tools/list", "prompts/list", "resources/list", "resources/templates/list", "resources/read":
		if upstream, ok := out["ttlMs"]; ok && intFromAny(upstream) < ttlMs {
			ttlMs = intFromAny(upstream)
		}
		if ttlMs < 0 {
			ttlMs = 0
		}
		if scope != "public" {
			scope = "private"
		}
		out["ttlMs"] = ttlMs
		out["cacheScope"] = scope
	default:
		delete(out, "ttlMs")
		delete(out, "cacheScope")
	}
	return out
}
