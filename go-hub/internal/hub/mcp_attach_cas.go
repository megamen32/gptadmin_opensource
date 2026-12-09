package hub

import (
	"errors"
	"strings"
)

// mcpAttachConditionalArgs binds an attachment write to the configuration
// snapshot admitted by the same executor. Older executors must fail closed.
func mcpAttachConditionalArgs(config map[string]any, agents []map[string]any, conditional bool) (map[string]any, error) {
	if !conditional {
		return nil, errors.New("MCP attachment requires conditional updates; update this machine")
	}
	ref, ok := config["ref"].(string)
	if !ok || ref == "" || strings.TrimSpace(ref) != ref || agents == nil {
		return nil, errors.New("MCP configuration snapshot is unavailable")
	}
	revision := "absent"
	found := false
	for _, agent := range agents {
		agentRef, ok := agent["ref"].(string)
		if !ok || agentRef == "" || strings.TrimSpace(agentRef) != agentRef {
			return nil, errors.New("MCP configuration snapshot is invalid")
		}
		if agentRef != ref {
			continue
		}
		if found {
			return nil, errors.New("MCP configuration snapshot is ambiguous")
		}
		observed, ok := agent["config_revision"].(string)
		if !ok || observed == "" || observed == "absent" || strings.TrimSpace(observed) != observed {
			return nil, errors.New("MCP configuration revision is unavailable")
		}
		revision, found = observed, true
	}
	return map[string]any{"action": "upsert", "config": config, "expected_revision": revision}, nil
}
