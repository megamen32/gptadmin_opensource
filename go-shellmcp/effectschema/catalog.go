package effectschema

import "maps"

func effectFor(kind, name string) map[string]any {
	switch kind {
	case "hub":
		switch name {
		case "discover", "schema", "search", "expand", "status", "pending", "settings_schema", "settings_get", "settings_history", "agent_policy_get", "agent_tombstones", "stale_cleanup_preview":
			return descriptor("idempotent")
		case "settings_set", "settings_rollback", "approve_pending_server", "agent_policy_set", "stale_cleanup_run":
			return map[string]any{"class": "unknown", "requires_ordered_coordinator": true}
		}
	case "shell", "file", "control":
		switch name {
		case "system_info", "system_inspect", "system_resource_summary", "control_catalog":
			return descriptor("idempotent")
		}
	}
	// Mixed-action tools and unknown external effects are never safe to replay by default.
	return descriptor("unknown")
}

// WithEffects decorates full schemas without changing cached declarations or trusting child hints.
func WithEffects(kind string, tools []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		entry := maps.Clone(tool)
		meta, _ := tool["_meta"].(map[string]any)
		fresh := make(map[string]any, len(meta)+1)
		maps.Copy(fresh, meta)
		name, _ := tool["name"].(string)
		if name == "file_transfer" && (kind == "file" || kind == "shell") && meta[MetadataKey] != nil {
			fresh[MetadataKey] = NativeFileTransfer()[MetadataKey]
		} else {
			fresh[MetadataKey] = effectFor(kind, name)
		}
		entry["_meta"] = fresh
		out = append(out, entry)
	}
	return out
}
