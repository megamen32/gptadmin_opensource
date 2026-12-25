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

// selectConnectionToolList prefers the list of the exact connection. Every
// sign-in of an app creates a new connection id, so the list of the app's own
// registration applies when that id has none.
func selectConnectionToolList(lists map[string]any, connection, registration string) []string {
	if names := stringSlice(lists[connection]); len(names) > 0 {
		return names
	}
	return stringSlice(lists[registration])
}

// connectionToolList reads the list of the authenticated connection, whose id
// the execution journal shows.
func (s *Server) connectionToolList(r *http.Request) []string {
	if r == nil {
		return nil
	}
	origin, _ := r.Context().Value(launchConnectionKey{}).(executionOrigin)
	if origin.ConnectionID == "" {
		return nil
	}
	s.mu.Lock()
	lists := mapValue(s.settings.Values[connectionToolListsSetting])
	registration := s.oauthClients[origin.ConnectionID].RegistrationID
	s.mu.Unlock()
	return selectConnectionToolList(lists, origin.ConnectionID, registration)
}

// firstUnknownConnection returns a newly listed id that is neither stored nor
// usable by a connection. Stored ids stay writable after their connection is
// gone, so a stale entry cannot block other changes.
func firstUnknownConnection(requested, stored map[string]any, usable map[string]bool) (string, bool) {
	for _, id := range slices.Sorted(maps.Keys(requested)) {
		if _, known := stored[id]; !known && !usable[id] {
			return id, true
		}
	}
	return "", false
}

// unknownListedConnectionLocked observes which requested ids a connection can
// present. A refresh-token row and the shared client id of named tokens cannot.
func (s *Server) unknownListedConnectionLocked(requested map[string]any) (string, bool) {
	usable := make(map[string]bool, len(requested))
	for id := range requested {
		token, named := s.managedMCP[id]
		_, registered := s.oauthClients[id]
		usable[id] = registered || (named && token.TokenKind != "oauth_refresh")
	}
	return firstUnknownConnection(requested, mapValue(s.settings.Values[connectionToolListsSetting]), usable)
}
