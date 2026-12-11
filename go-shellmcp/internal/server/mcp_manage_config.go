package server

import (
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

const mcpManageDescription = "Manage child MCP servers on this host. Inspect: list/status/config. Change: upsert/remove/enable/disable/restart. " +
	"Add stdio: {action:'upsert', config:{ref:'x', command:'npx', args:['-y','pkg']}}. " +
	"Add protected stdio credentials with write-only protected_env:{SSH_PASSWORD:value}; omission retains them, clear_protected_env:true removes them. Use an absolute command and literal public env. " +
	"Add remote: {action:'upsert', config:{ref:'x', url:'https://host/mcp'}} (transport streamable-http by default, 'sse' also accepted); " +
	"for an OAuth server add oauth:{enabled:true}, then {action:'oauth_start', ref} returns authorization_url for a human and {action:'oauth_state', ref} shows progress. " +
	"Use the child: mcp_tools {ref} and mcp_call {ref, name, arguments} on this same control target, or target mcp:shell:<host>:<ref>. " +
	"A remote URL is reached from this host; no SSH tunnel is implied."

func mcpManageConfigSchema() map[string]any {
	str := map[string]any{"type": "string"}
	return map[string]any{
		"type":                 []string{"object", "null"},
		"additionalProperties": true,
		"description":          "upsert only. ref is required (or pass top-level ref). stdio needs command; remote needs url.",
		"properties": map[string]any{
			"ref":                 str,
			"name":                str,
			"command":             map[string]any{"type": "string", "description": "stdio executable"},
			"args":                map[string]any{"type": "array", "items": str},
			"env":                 map[string]any{"type": "object", "additionalProperties": str},
			"protected_env":       map[string]any{"type": "object", "minProperties": 1, "additionalProperties": str, "writeOnly": true, "description": "Literal credentials stored durably outside the registry; omission retains the bound record"},
			"clear_protected_env": map[string]any{"type": "boolean", "description": "Explicitly remove the stored stdio environment"},
			"cwd":                 str,
			"transport":           map[string]any{"type": "string", "enum": []string{"stdio", "streamable-http", "sse"}, "description": "inferred from command/url when omitted"},
			"url":                 map[string]any{"type": "string", "description": "remote MCP endpoint"},
			"headers":             map[string]any{"type": "object", "additionalProperties": str, "description": "values may use ${ENV_NAME}"},
			"oauth":               map[string]any{"type": []string{"object", "boolean"}, "description": "true or {enabled:true, scope?} for an OAuth remote server"},
			"enabled":             map[string]any{"type": "boolean", "default": true},
		},
	}
}

// normalizeUpsertAgent fills what a caller would otherwise have to guess:
// the ref from the top-level argument, the transport from command/url,
// common transport spellings, and oauth:true.
func normalizeUpsertAgent(agent supervisor.Agent, ref string, raw map[string]any) supervisor.Agent {
	agent.Ref = strings.TrimSpace(agent.Ref)
	if agent.Ref == "" {
		agent.Ref = strings.TrimSpace(ref)
	}
	if strings.TrimSpace(agent.Name) == "" {
		agent.Name = agent.Ref
	}
	agent.Transport = normalizeTransport(agent.Transport, agent.Command, agent.URL)
	if o, ok := raw["oauth"].(map[string]any); ok && agent.OAuth != nil {
		if _, explicit := o["enabled"]; !explicit {
			agent.OAuth.Enabled = true
		}
	}
	return agent
}

func normalizeTransport(transport, command, url string) string {
	switch strings.ToLower(strings.TrimSpace(transport)) {
	case "":
		if strings.TrimSpace(url) != "" && strings.TrimSpace(command) == "" {
			return "streamable-http"
		}
		if strings.TrimSpace(command) != "" {
			return "stdio"
		}
		return ""
	case "http", "streamable_http", "streamablehttp", "streamable-http", "https":
		return "streamable-http"
	case "sse":
		return "sse"
	case "stdio":
		return "stdio"
	}
	return transport
}

// upsertConfigForDecode accepts oauth:true/false as shorthand for
// oauth:{enabled:...}; the stored registry keeps the object form.
func upsertConfigForDecode(config map[string]any) map[string]any {
	enabled, isBool := config["oauth"].(bool)
	if !isBool {
		return config
	}
	out := make(map[string]any, len(config))
	for k, v := range config {
		out[k] = v
	}
	if enabled {
		out["oauth"] = map[string]any{"enabled": true}
	} else {
		delete(out, "oauth")
	}
	return out
}
