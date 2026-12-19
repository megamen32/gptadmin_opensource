package hub

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// Machine search treats every enrolled target as a machine card: registry
// name, human label, aliases, host, address, state and last seen. Matching is
// substring and token based over all identity surfaces, so the owner's words
// ("Airlock WPS") find a machine whose registry name or hostname only shares
// one token.
const (
	machineMatchExact   = 10000
	machineMatchFull    = 1000
	machineMatchNearest = "nearest"
)

var machineSearchMetaKeys = []string{"label", "aliases", "tags", "hostname", "host", "url", "ip", "address", "child_ref"}

// machineHostForID returns the host suffix that disambiguates duplicate short
// names: mcp:<host>:<ref> → <host>, shell:<x> → <x>.
func machineHostForID(id string) string {
	if strings.HasPrefix(id, "mcp:") {
		parts := strings.Split(id, ":")
		if len(parts) >= 3 {
			return parts[len(parts)-2]
		}
	}
	return strings.TrimPrefix(id, "shell:")
}

// machineShortName is the human-unique form "name@host" used when several
// targets carry the same short name.
func machineShortName(a Agent) string {
	host := machineHostForID(a.AgentID)
	if firstString(a.Meta, "hostname") != "" {
		host = firstString(a.Meta, "hostname")
	}
	if host == "" {
		return a.Name
	}
	return a.Name + "@" + host
}

func machineMetaValues(meta map[string]any, key string) []string {
	if value, ok := meta[key]; ok {
		if text := strings.TrimSpace(fmt.Sprint(value)); text != "" && text != "<nil>" {
			if _, isSlice := value.([]any); isSlice {
				return stringSlice(value)
			}
			if _, isSlice := value.([]string); isSlice {
				return stringSlice(value)
			}
			return []string{text}
		}
	}
	return nil
}

// machineSearchText flattens every identity surface of a target into one
// lowercase line: registry name, route name, label, aliases, hostname, url,
// ip, tags, tags-like metadata and the child ref.
func machineSearchText(a Agent) string {
	parts := []string{a.AgentID, a.Name, a.Label, machineShortName(a)}
	for _, key := range machineSearchMetaKeys {
		parts = append(parts, machineMetaValues(a.Meta, key)...)
	}
	return strings.ToLower(strings.Join(parts, " "))
}

func machineRowSearchText(row map[string]any) string {
	meta := mapValue(row["meta"])
	parts := []string{firstString(row, "label"), firstString(row, "host"), firstString(row, "address")}
	for _, key := range machineSearchMetaKeys {
		parts = append(parts, machineMetaValues(meta, key)...)
	}
	return strings.ToLower(strings.Join(parts, " "))
}

// machineMatchScore scores one target against the query. Exact name, label or
// alias wins; a whole-query substring follows; otherwise the score is the
// count of query tokens (three characters or more) found in the searchable
// text, and zero when nothing matches.
func machineMatchScore(text, id, name, label string, query string) int {
	if query == "" {
		return 1
	}
	for _, surface := range []string{id, name, label} {
		if surface != "" && strings.EqualFold(surface, query) {
			return machineMatchExact
		}
	}
	if strings.Contains(text, query) {
		return machineMatchFull
	}
	score := 0
	seen := map[string]bool{}
	for _, term := range strings.Fields(query) {
		term = strings.Trim(term, ":,.;!?()[]{}\"'")
		if len(term) < 3 || term == "mcp" || seen[term] {
			continue
		}
		seen[term] = true
		if strings.Contains(text, term) {
			score++
		}
	}
	return score
}

// machineCard is the one-row answer for one machine: registry name, human
// label, address, state and last seen.
func machineCard(a Agent, match string) map[string]any {
	card := map[string]any{
		"server_id": a.AgentID,
		"name":      a.Name,
		"state":     a.Status,
		"last_seen": a.LastSeen,
		"host":      machineHostForID(a.AgentID),
	}
	if a.Label != "" {
		card["label"] = a.Label
	}
	if aliases := machineAliases(a.Meta, fleetShortShellName(a)); len(aliases) > 0 {
		card["aliases"] = aliases
	}
	for _, key := range []string{"url", "hostname", "host"} {
		if address := firstString(a.Meta, key); address != "" {
			card["address"] = address
			break
		}
	}
	if card["address"] == nil && card["host"] != "" {
		card["address"] = card["host"]
	}
	if match != "" {
		card["match"] = match
	}
	return card
}

// machineRegistryName is the registry name of a target without the route
// prefix: shell:<x> → <x>, mcp:<host>:<ref> → <ref>.
func machineRegistryName(id string) string {
	if strings.HasPrefix(id, "shell:") {
		return strings.TrimPrefix(id, "shell:")
	}
	if strings.HasPrefix(id, "mcp:") {
		parts := strings.Split(id, ":")
		if len(parts) >= 3 {
			return parts[len(parts)-1]
		}
	}
	return ""
}

func machineCardFromRow(row map[string]any, match string) map[string]any {
	id := firstString(row, "server_id")
	// A paired surface (control:, file:) is a surface of another server,
	// not a machine of its own: machine cards never duplicate it.
	if firstString(mapValue(row["meta"]), "backing_server_id") != "" {
		return nil
	}
	name := firstString(row, "name")
	displayName := ""
	if registry := machineRegistryName(id); registry != "" && name != registry {
		displayName = name
		name = registry
	}
	label := firstString(row, "label")
	card := map[string]any{
		"server_id": id,
		"name":      name,
		"state":     firstString(row, "status"),
		"last_seen": row["last_seen"],
		"host":      machineHostForID(id),
	}
	if displayName != "" {
		card["display_name"] = displayName
	}
	if label != "" {
		card["label"] = label
	}
	if aliases := machineAliases(mapValue(row["meta"]), fleetShortShellNameFromRow(row)); len(aliases) > 0 {
		card["aliases"] = aliases
	}
	for _, key := range []string{"address", "url", "hostname", "host"} {
		if address := firstString(row, key); address != "" {
			card["address"] = address
			break
		}
	}
	if card["address"] == nil {
		for _, key := range []string{"url", "hostname", "host"} {
			if address := firstString(mapValue(row["meta"]), key); address != "" {
				card["address"] = address
				break
			}
		}
	}
	if card["address"] == nil && card["host"] != "" {
		card["address"] = card["host"]
	}
	if match != "" {
		card["match"] = match
	}
	return card
}

// applyNearestMatch keeps full matches (exact or whole-query substring or all
// tokens) when any exist. Without a full match it keeps rows that matched at
// least one token and marks them nearest, so "Airlock WPS" surfaces the
// airlock machine instead of answering "not found".
func applyNearestMatch(rows []map[string]any, query string, score func(map[string]any, string) int) []map[string]any {
	if query == "" {
		return rows
	}
	full := make([]map[string]any, 0, len(rows))
	partial := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if score(row, query) >= machineMatchFull {
			full = append(full, row)
			continue
		}
		partial = append(partial, row)
	}
	if len(full) > 0 {
		return full
	}
	for _, row := range partial {
		if _, present := row["match"]; !present {
			row["match"] = machineMatchNearest
		}
	}
	return partial
}

func machineAgentMatchScore(a Agent, query string) int {
	if query != "" && fleetShortShellName(a) == query {
		return machineMatchExact
	}
	return machineMatchScore(machineSearchText(a), a.AgentID, a.Name, a.Label, query)
}

// machineSearchForRequest answers search({kind:"machine"}): one row per
// target across every state, narrowed by status when given.
func (s *Server) machineSearchForRequest(r *http.Request, args map[string]any) map[string]any {
	query := strings.ToLower(strings.TrimSpace(firstString(args, "query")))
	status := firstString(args, "status")
	limit := intFromAny(args["limit"])
	if limit == 0 {
		limit = 10
	}
	if limit < 1 || limit > 20 {
		return map[string]any{"status": "failed", "error": "limit must be 1..20"}
	}
	s.mu.Lock()
	agents := s.publicAgentsLocked(r)
	byID := make(map[string]Agent, len(agents))
	cards := make([]map[string]any, 0, len(agents))
	scores := make(map[string]int, len(agents))
	for _, a := range agents {
		byID[a.AgentID] = a
		if !strings.HasPrefix(a.AgentID, "shell:") && !strings.HasPrefix(a.AgentID, "mcp:") {
			continue
		}
		if status != "" && a.Status != status {
			continue
		}
		score := machineAgentMatchScore(a, query)
		if query != "" && score == 0 {
			continue
		}
		cards = append(cards, machineCard(a, ""))
		scores[a.AgentID] = score
	}
	s.mu.Unlock()
	sort.SliceStable(cards, func(i, j int) bool {
		left, right := scores[firstString(cards[i], "server_id")], scores[firstString(cards[j], "server_id")]
		if left != right {
			return left > right
		}
		return intFromAny(cards[i]["last_seen"]) > intFromAny(cards[j]["last_seen"])
	})
	cards = applyNearestMatch(cards, query, func(row map[string]any, q string) int {
		agent, ok := byID[firstString(row, "server_id")]
		if !ok {
			return 0
		}
		return machineAgentMatchScore(agent, q)
	})
	if len(cards) > limit {
		cards = cards[:limit]
	}
	return map[string]any{"status": "completed", "kind": "machine", "machines": cards, "count": len(cards)}
}
