package hub

import (
	"encoding/json"
	"sort"
	"strings"
)

func schemaPresentation(target string, payload map[string]any, typed bool) map[string]any {
	if !typed {
		return payload
	}
	out := cloneMap(payload)
	out["typescript"] = codeModeTypeScriptSignature(target, firstString(payload, "tool"), payload)
	return out
}

// codeModeTypeScriptSignature presents declared schemas; validation uses JSON Schema.
func codeModeTypeScriptSignature(target, tool string, definition map[string]any) string {
	t, _ := json.Marshal(target)
	n, _ := json.Marshal(tool)
	return "type Tool = (args: " + schemaTypeScript(definition["inputSchema"], 0) + ") => Promise<" + schemaTypeScript(definition["outputSchema"], 0) + ">; // await tools[" + string(t) + "][" + string(n) + "](args)"
}

func schemaTypeScript(value any, depth int) string {
	if depth > 12 {
		return "unknown"
	}
	s, ok := value.(map[string]any)
	if !ok || s == nil {
		return "unknown"
	}
	if _, exists := s["$ref"]; exists {
		return "unknown"
	}
	if values := outputRows(s["enum"]); len(values) > 0 {
		parts := make([]string, 0, len(values))
		for _, v := range values {
			b, err := json.Marshal(v)
			if err != nil {
				return "unknown"
			}
			parts = append(parts, string(b))
		}
		return strings.Join(parts, " | ")
	}
	if types := outputRows(s["type"]); len(types) > 0 {
		if len(types) > 7 {
			return "unknown"
		}
		seen := map[string]bool{}
		for _, raw := range types {
			kind, ok := raw.(string)
			if !ok || seen[kind] {
				return "unknown"
			}
			seen[kind] = true
		}
		parts := make([]string, 0, len(types))
		for _, kind := range types {
			branch := cloneMap(s)
			branch["type"] = kind
			parts = append(parts, schemaTypeScript(branch, depth+1))
		}
		return strings.Join(parts, " | ")
	}
	switch firstString(s, "type") {
	case "string":
		return "string"
	case "integer", "number":
		return "number"
	case "boolean":
		return "boolean"
	case "null":
		return "null"
	case "array":
		return "Array<" + schemaTypeScript(s["items"], depth+1) + ">"
	case "object":
		props := mapValue(s["properties"])
		keys := make([]string, 0, len(props))
		for key := range props {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		required := map[string]bool{}
		for _, raw := range outputRows(s["required"]) {
			if key, ok := raw.(string); ok {
				required[key] = true
			}
		}
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			quoted, _ := json.Marshal(key)
			optional := "?"
			if required[key] {
				optional = ""
			}
			parts = append(parts, string(quoted)+optional+": "+schemaTypeScript(props[key], depth+1))
		}
		if extra, present := s["additionalProperties"]; !present || extra != false {
			parts = append(parts, "[key: string]: unknown")
		}
		return "{ " + strings.Join(parts, "; ") + " }"
	default:
		return "unknown"
	}
}
