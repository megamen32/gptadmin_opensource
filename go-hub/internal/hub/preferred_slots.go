package hub

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

var slotNames = [...]string{"browser_use", "computer_use", "secrets", "memory"}
var slotDefaults = map[string]string{"browser_use": "bezbrowser", "computer_use": "agent-desktop", "secrets": "builtin", "memory": "disabled"}
var memoryProvider = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
var humanSecrets = map[string]string{
	"edge-autofill":              "Ask the user to select a saved login in Edge. Browser autofill only.",
	"windows-credential-manager": "The user manages saved credentials in Windows Credential Manager. No vault API here.",
	"windows-hello":              "Ask the user to confirm Windows Hello or a passkey when prompted. No password access.",
}

func validSlot(slot, choice string) bool {
	provider, ok := slotDefaults[slot]
	return ok && (choice == provider || choice == "disabled" || choice == "inherit" || slot == "secrets" && humanSecrets[choice] != "" || slot == "memory" && memoryProvider.MatchString(choice))
}

func validateSlotSettings(value any) (any, error) {
	groups, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("preferred_slots requires a defaults or shell:<host> map")
	}
	for group, v := range groups {
		prefs, ok := v.(map[string]any)
		if !ok || group != "defaults" && (!strings.HasPrefix(group, "shell:") || len(group) == 6) {
			return nil, fmt.Errorf("invalid preferred_slots group")
		}
		for slot, raw := range prefs {
			p, _ := raw.(string)
			if !validSlot(slot, p) || group == "defaults" && p == "inherit" {
				return nil, fmt.Errorf("invalid preferred slot or provider")
			}
		}
	}
	return groups, nil
}

func effectiveSlot(slot, global, machine, local string) string {
	if local == "disabled" {
		return "disabled"
	}
	for _, p := range []string{machine, local, global} {
		if p == "" || p == "inherit" {
			continue
		}
		if !validSlot(slot, p) {
			return "disabled"
		}
		return p
	}
	return slotDefaults[slot]
}

// Only caller-visible agents enter this projection. Never copy provider metadata,
// free-form errors, arguments or credentials into model instructions.
func (s *Server) preferredSlots(r *http.Request) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings := mapValue(s.settings.Values["preferred_slots"])
	defaults := mapValue(settings["defaults"])
	agents := s.publicAgentsLocked(r)
	visible := map[string]Agent{}
	for _, a := range agents {
		if profileAllowsTarget(r, a.AgentID) && agentOwnerProfileAllowed(r, a) {
			visible[a.AgentID] = a
		}
	}
	rows := []map[string]any{}
	for _, a := range agents {
		id := a.AgentID
		if !strings.HasPrefix(id, "shell:") || visible[id].AgentID == "" || a.Status != "online" {
			continue
		}
		local := strings.Split(firstString(a.Meta, "slot_choices"), ",")
		row := map[string]any{"machine": id}
		for i, slot := range slotNames {
			choice := ""
			if (len(local) == len(slotNames) || len(local) == len(slotNames)-1) && i < len(local) {
				choice = local[i]
			}
			p := effectiveSlot(slot, firstString(defaults, slot), firstString(mapValue(settings[id]), slot), choice)
			item := map[string]any{"state": "unavailable"}
			row[slot] = item
			switch {
			case p == "disabled":
				item["state"] = "disabled"
			case p == "builtin":
				if authorizeToolCall(r, "hub", "secret_request") == nil {
					item["state"] = "ready"
					item["provider"] = p
					item["call"] = secretRequestExample
				}
			case humanSecrets[p] != "":
				if strings.EqualFold(firstString(a.Meta, "os"), "windows") {
					item["state"] = "human_required"
					item["provider"] = p
					item["next"] = humanSecrets[p]
				}
			default:
				target := "mcp:" + id + ":" + p
				child, ok := visible[target]
				if !ok || !isChildMCPAgent(child) || authorizeToolCall(r, "hub", "exec") != nil || authorizeToolCall(r, "hub", "schema") != nil {
					continue
				}
				protocol := mapValue(mapValue(child.Meta["health"])["protocol"])
				switch firstString(protocol, "state") {
				case "unknown", "":
					if child.Status == "online" && child.Transport == "stdio" {
						item["state"] = "not_probed"
						item["next"] = fmt.Sprintf(`schema({target:%q}); check listed tools before use`, target)
					}
				case "auth_required", "permission_required":
					item["state"] = "permission_required"
				case "ready":
					if slot == "memory" {
						item["state"] = "not_probed"
						item["next"] = fmt.Sprintf(`schema({target:%q}); check listed tools and permissions before use`, target)
						continue
					}
					probe := "browser_status"
					if slot == "computer_use" {
						probe = "desktop_status"
					}
					if child.Status == "online" && intFromAny(protocol["tools_count"]) > 0 && firstString(protocol, "slot_probe") == probe && authorizeToolCall(r, target, probe) == nil {
						item["state"] = "protocol_ready"
						item["provider"] = p
						item["target"] = target
						item["next"] = fmt.Sprintf(`schema({target:%q,tool:%q}); exec: return await mcp.call(%q,%q,{}); verify session and permissions`, target, probe, target, probe)
					}
				}
			}
		}
		rows = append(rows, row)
	}
	return map[string]any{"slots": rows}
}
