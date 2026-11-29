package hub

import (
	"fmt"
	"net/http"
	"strings"
)

// Root MCP onboarding is independent of the potentially large, versioned
// operator document. Only delivery of that document can satisfy its receipt.
const agentMap = `Start here: discover({query:"name or child ref"}) resolves registered targets and child connection details even while tool catalogs load. search({query:"capability",target}) finds tools. Read schema({target,tool}) before calling.
` + secretRequestRule + `
ro and exec take JavaScript: return await mcp.call(target,tool,args). Use ro for allowed reads, exec for authorized writes or external calls. Use the returned target ID. shell:<host> runs host tools; mcp:shell:<host>:<child> addresses a child. On control:<host>, mcp_tools({ref}) lists its live tools; mcp_call({ref,name,arguments}) calls one. Copy the exact ref from discover. For stdio children, exec on the same control target with mcp_manage({action:"restart",ref}) when a restart is authorized.
Use typed APIs first, bezbrowser/browser_status for browsers, XERJ for indexed projects, local rg for exact paths, GrepMesh for unknown locations across hosts. For host skills, use system_inspect on the shell target: list_directory in the user's absolute .agents/skills, .codex/skills or harness skills directory, then read_file on the selected SKILL.md. Use the same read for project AGENTS.md.
For long calls use mcp.tasks.start and mcp.tasks.result; poll job({id}) for a returned job ID. expand({id,path}) reads saved output. Read the profile rules at gptadmin://startup-instructions or schema({target:"hub",detail:"full"}). Reuse context or call_ref when supplied.`

func childDiagnostic(parent, ref string) string {
	return fmt.Sprintf("return await mcp.call(%q, %q, {action:%q,ref:%q})", "control:"+strings.TrimPrefix(parent, "shell:"), "mcp_manage", "status", ref)
}

func connectorClientSchema() map[string]any {
	return map[string]any{"type": "string", "description": "With query, request connection instructions for this MCP client (e.g. Claude or ChatGPT)."}
}
func addChildLookup(entry, server map[string]any, client string) {
	meta := mapValue(server["meta"])
	parent, ref := firstString(meta, "parent_server_id"), firstString(meta, "child_ref")
	if parent == "" || ref == "" {
		return
	}
	entry["parent"], entry["ref"] = parent, ref
	health := mapValue(meta["health"])
	protocol := mapValue(health["protocol"])
	entry["process"] = firstString(mapValue(health["process"]), "state")
	entry["protocol"] = firstString(protocol, "state")
	entry["tools_count"] = protocol["tools_count"]
	if firstString(protocol, "state") != "ready" {
		entry["last_error"] = protocol["last_error"]
		if firstString(protocol, "last_error") == "" {
			entry["last_error"] = "No protocol error was recorded. Check the owner executor for current status."
		}
		entry["next_action"] = map[string]any{"tool": "ro", "arguments": map[string]any{"code": childDiagnostic(parent, ref)}}
	}
	if endpoint := firstString(meta, "public_mcp_endpoint"); endpoint != "" {
		entry["public_mcp_endpoint"] = endpoint
		if truthy(mapValue(meta["public_mcp_auth"])["oauth"]) {
			entry["auth_type"] = "OAuth"
			switch strings.ToLower(client) {
			case "claude":
				entry["connect_hint"] = "In Claude, add a custom connector with public_mcp_endpoint and complete OAuth."
			case "chatgpt":
				entry["connect_hint"] = "In ChatGPT developer mode, create an app with public_mcp_endpoint and select OAuth."
			default:
				entry["connect_hint"] = "Add public_mcp_endpoint as a remote MCP server and complete OAuth in the client."
			}
		}
	}
}

func (s *Server) mcpReauthorization(r *http.Request, cause string) map[string]any {
	return map[string]any{"error": cause, "next_step": secretCredentialHint, "authorization_endpoint": s.origin(r) + "/oauth/authorize", "next_action": "Reconnect the GPTAdmin connector in your client and open its OAuth link to authorize this session."}
}
