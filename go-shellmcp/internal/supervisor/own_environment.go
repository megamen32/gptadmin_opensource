package supervisor

import "strings"

// ownCredential reports whether a variable holds a credential this process
// itself runs on. The hub and the executor share one process on a node, so
// both sets of names are listed.
func ownCredential(name string) bool {
	switch strings.ToUpper(name) {
	case "CTL_TOKEN", "GPTADMIN_CTL_TOKEN",
		"SHELL_TOKEN", "SHELLMCP_TOKEN",
		"MCP_RELAY_AGENT_TOKEN", "GPTADMIN_MCP_RELAY_AGENT_TOKEN",
		"MCP_BRIDGE_KEY", "GPTADMIN_MCP_BRIDGE_KEY",
		"OAUTH_CLIENT_SECRET", "OAUTH_SECRET", "ADMIN_PASSWORD",
		"SHELLMCP_CONNECTION_RIGHTS_KEY", "SHELLMCP_UPDATE_TOKEN",
		"GPTADMIN_FRP_DNS_API_KEY", "FRP_TOKEN",
		"SSH_PASSWORD", "SSH_KEY":
		return true
	}
	return strings.HasSuffix(strings.ToUpper(name), "_MCP_BEARER")
}

// InheritedEnvironment is the part of this process's environment that a
// connector may inherit. A connector that needs one of the removed values names
// it in its own env, for example {"CTL_TOKEN": "${CTL_TOKEN}"}.
func InheritedEnvironment(parent []string) []string {
	result := make([]string, 0, len(parent))
	for _, pair := range parent {
		if name, _, _ := strings.Cut(pair, "="); !ownCredential(name) {
			result = append(result, pair)
		}
	}
	return result
}
