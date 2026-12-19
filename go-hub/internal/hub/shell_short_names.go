package hub

import (
	"fmt"
	"regexp"
	"strings"
)

var fleetShellRegistryName = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9-]*-)?(node-[0-9]+)$`)

func isFleetShortShellName(name string) bool {
	matches := fleetShellRegistryName.FindStringSubmatch(name)
	return len(matches) == 2 && matches[1] == name
}

// Only the registered, identified online shell route can supply the
// conventional short name. Neither mutable labels nor fuzzy search supplies it.
func fleetShortShellName(agent Agent) string {
	route, ok := strings.CutPrefix(agent.AgentID, "shell:")
	if !ok || agent.Status != "online" || firstString(agent.Meta, "server_id") == "" ||
		firstString(agent.Meta, "fingerprint") == "" {
		return ""
	}
	if matches := fleetShellRegistryName.FindStringSubmatch(route); len(matches) == 2 {
		return matches[1]
	}
	return ""
}

func resolveFleetShortShellName(agents map[string]Agent, target, name string) (string, error) {
	found := ""
	for id, agent := range agents {
		if fleetShortShellName(agent) != name {
			continue
		}
		if found != "" {
			return "", fmt.Errorf("ambiguous shell target %q; use an exact registry ID", target)
		}
		found = id
	}
	if found != "" {
		return found, nil
	}
	return target, nil
}

func fleetShortShellNameFromRow(row map[string]any) string {
	return fleetShortShellName(Agent{
		AgentID: firstString(row, "server_id"), Status: firstString(row, "status"), Meta: mapValue(row["meta"]),
	})
}

func machineAliases(meta map[string]any, fleetName string) []string {
	aliases := machineMetaValues(meta, "aliases")
	if fleetName == "" {
		return aliases
	}
	for _, alias := range aliases {
		if alias == fleetName {
			return aliases
		}
	}
	return append(append([]string(nil), aliases...), fleetName)
}
