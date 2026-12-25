package hub

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"unicode"
)

// connection_tool_lists shortens tools/list for named connections, because
// some models stop calling tools when they are offered many. It is
// presentation only: tools/call, exec and every authority check ignore it.
const (
	connectionToolListsSetting  = "connection_tool_lists"
	connectionToolListsMaxItems = 256
	connectionIDMaxBytes        = 256
)

func isCodeEntryTool(name string) bool { return name == "exec" || name == "ro" }

// validateConnectionToolLists accepts {"<connection id>": ["exec", ...]} and
// returns every list in catalog order. A list must keep a code entry point,
// since that is how the hidden tools stay reachable.
func validateConnectionToolLists(value any) (any, error) {
	lists, ok := value.(map[string]any)
	if !ok || len(lists) > connectionToolListsMaxItems {
		return nil, fmt.Errorf("%s must be an object with at most %d connections", connectionToolListsSetting, connectionToolListsMaxItems)
	}
	known := append(slices.Clone(publicCatalogNames), exposeToolName)
	clean := make(map[string]any, len(lists))
	for connection, raw := range lists {
		invalidRune := func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }
		if connection == "" || len(connection) > connectionIDMaxBytes || strings.ContainsFunc(connection, invalidRune) {
			return nil, fmt.Errorf("%s has an invalid connection id", connectionToolListsSetting)
		}
		items, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("%s for %s must be a list of tool names", connectionToolListsSetting, connection)
		}
		wanted := make(map[string]bool, len(items))
		for _, item := range items {
			name, _ := item.(string)
			if !slices.Contains(known, name) || wanted[name] {
				return nil, fmt.Errorf("%s for %s: use each of these names at most once: %s", connectionToolListsSetting, connection, strings.Join(known, ", "))
			}
			wanted[name] = true
		}
		if !wanted["exec"] && !wanted["ro"] {
			return nil, fmt.Errorf("%s for %s must keep exec or ro, otherwise the other tools become unreachable", connectionToolListsSetting, connection)
		}
		ordered := make([]any, 0, len(wanted))
		for _, name := range known {
			if wanted[name] {
				ordered = append(ordered, name)
			}
		}
		clean[connection] = ordered
	}
	return clean, nil
}

// presentConnectionTools keeps the selected tools. If the caller may not use
// any selected code entry point, it keeps the whole catalog instead of
// stranding the connection.
func presentConnectionTools(tools []map[string]any, names []string) []map[string]any {
	if len(names) == 0 {
		return tools
	}
	kept := make([]map[string]any, 0, len(names))
	codeEntry := false
	for _, tool := range tools {
		if name := firstString(tool, "name"); slices.Contains(names, name) {
			kept = append(kept, tool)
			codeEntry = codeEntry || isCodeEntryTool(name)
		}
	}
	if !codeEntry {
		return tools
	}
	return kept
}

// connectionToolList reads the list of the authenticated connection, whose id
// the execution journal shows. Every sign-in of an app creates a new id, so
// the list of the app's own registration applies when that id has none.
func (s *Server) connectionToolList(r *http.Request) []string {
	if r == nil {
		return nil
	}
	origin, _ := r.Context().Value(launchConnectionKey{}).(executionOrigin)
	if origin.ConnectionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lists := mapValue(s.settings.Values[connectionToolListsSetting])
	if names := stringSlice(lists[origin.ConnectionID]); len(names) > 0 {
		return names
	}
	return stringSlice(lists[s.oauthClients[origin.ConnectionID].RegistrationID])
}

// unknownListedConnectionLocked returns a newly listed id that no connection
// would ever present, such as a refresh-token row or the shared client id of
// named tokens. Ids that are already stored stay writable after their
// connection is gone, so a stale entry cannot block other changes.
func (s *Server) unknownListedConnectionLocked(lists map[string]any) (string, bool) {
	stored := mapValue(s.settings.Values[connectionToolListsSetting])
	for _, id := range slices.Sorted(maps.Keys(lists)) {
		token, named := s.managedMCP[id]
		_, registered := s.oauthClients[id]
		if _, known := stored[id]; !known && !registered && (!named || token.TokenKind == "oauth_refresh") {
			return id, true
		}
	}
	return "", false
}
