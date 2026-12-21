package effectschema

import (
	"maps"
	"strings"
)

func effectFor(kind, name string) map[string]any {
	switch kind {
	case "hub":
		switch name {
		case "discover", "schema", "search", "expand", "status", "pending", "agent_policy_get", "agent_tombstones", "stale_cleanup_preview", "inspect", "resource_receipt", "operations":
			return descriptor("idempotent")
		case "approve_pending_server", "agent_policy_set", "stale_cleanup_run", "access_clients", "access_profiles", "instruction_sets":
			return map[string]any{"class": "unknown", "requires_ordered_coordinator": true}
		}
		fallthrough // control:hub exports a subset of the Hub catalog.
	case "control":
		switch name {
		case "control_catalog", "settings_schema", "settings_get", "settings_history", "diagnose", "handover_status", "webhook_routes_list", "webhook_job_get":
			return descriptor("idempotent")
		case "settings_set", "settings_rollback", "handover_start", "webhook_route_create", "webhook_route_replace", "webhook_route_delete":
			return map[string]any{"class": "unknown", "requires_ordered_coordinator": true}
		}
	case "shell", "file":
		switch name {
		case "system_info", "system_inspect", "system_resource_summary", "tasks":
			return descriptor("idempotent")
		}
	}
	// Mixed-action tools and unknown external effects are never safe to replay by default.
	return descriptor("unknown")
}

func targetKind(target string) string {
	if target == "hub" {
		return "hub"
	}
	kind, host, _ := strings.Cut(target, ":")
	if host == "" || (kind != "shell" && kind != "file" && kind != "control") {
		return "child"
	}
	return kind
}

// ForTarget recognizes only built-in routes. These descriptions never authorize replay.
func ForTarget(target string, tools []map[string]any) []map[string]any {
	return WithEffects(targetKind(target), tools)
}

// SearchMetadata projects just the reserved field, not unrelated upstream metadata.
func SearchMetadata(target, name string, tool map[string]any) map[string]any {
	return map[string]any{MetadataKey: toolEffect(targetKind(target), name, tool)}
}

func toolEffect(kind, name string, tool map[string]any) any {
	meta, _ := tool["_meta"].(map[string]any)
	if name == "file_transfer" && (kind == "file" || kind == "shell") && meta[MetadataKey] != nil {
		return NativeFileTransfer()[MetadataKey]
	}
	return effectFor(kind, name)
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
		fresh[MetadataKey] = toolEffect(kind, name, tool)
		entry["_meta"] = fresh
		out = append(out, entry)
	}
	return out
}
