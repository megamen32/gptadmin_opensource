package hub

import (
	"net/http"
	"sort"
)

// OperationDefinition describes an existing business operation, not permission
// to invoke it. Adapters retain their existing authentication and ACL checks.
type OperationDefinition struct {
	ID          string `json:"id"`
	Target      string `json:"target"`
	Tool        string `json:"tool"`
	Action      string `json:"action"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	CLI         string `json:"cli"`
	Scope       string `json:"scope"`
	ReadOnly    bool   `json:"read_only"`
	execute     func(*Server, string) instructionReadResult
	clientRead  func(authSnapshot, string, int64, bool, bool) clientAccessReadResult
	clientList  func([]managedMCPToken, authSnapshot, bool, bool, bool, int64) []managedClientListRow
	profileList func(map[string]AccessProfile) []AccessProfile
	profileGet  func(map[string]AccessProfile, string) (AccessProfile, bool)
}

var operationRegistry = []OperationDefinition{{
	ID: "instruction_sets.get", Target: "hub", Tool: firstString(instructionSetTool(), "name"), Action: "get",
	Method: http.MethodGet, Path: "/admin/api/instruction-sets/{id}",
	CLI: "gptadmin node instruction-set show", Scope: "named_non_default", ReadOnly: true,
	execute: (*Server).executeInstructionGet,
}, {
	ID: "instruction_sets.list", Target: "hub", Tool: firstString(instructionSetTool(), "name"), Action: "list",
	Method: http.MethodGet, Path: "/admin/api/instruction-sets",
	CLI: "gptadmin node instruction-set list", Scope: "default_and_named", ReadOnly: true,
	execute: (*Server).executeInstructionList,
}, {
	ID: "instruction_sets.default", Target: "hub", Tool: firstString(instructionSetTool(), "name"), Action: "get",
	Method: http.MethodGet, Path: "/admin/api/instruction-sets/default",
	CLI: "gptadmin instructions show", Scope: "default", ReadOnly: true,
	execute: (*Server).executeInstructionDefault,
}, {
	ID: "client_access.get", Target: "control:hub", Method: http.MethodGet,
	Path: "/admin/api/client-access/{id}", CLI: "gptadmin node client-access show",
	Scope: "owner", ReadOnly: true, clientRead: decideClientAccessRead,
}, {
	ID: "access_clients.list", Target: "hub", Tool: "access_clients", Action: "list",
	Method: http.MethodGet, Path: "/admin/api/clients", Scope: "managed_inventory", ReadOnly: true,
	clientList: decideManagedClientList,
}, {
	ID: "access_profiles.list", Target: "hub", Tool: "access_profiles", Action: "list",
	Method: http.MethodGet, Path: "/admin/api/access-profiles", Scope: "authorized_profiles", ReadOnly: true,
	profileList: decideAccessProfileList,
}, {
	ID: "access_profiles.get", Target: "hub", Tool: "access_profiles", Action: "get",
	Method: http.MethodGet, Path: "/admin/api/access-profiles/{id}", Scope: "authorized_profile", ReadOnly: true,
	profileGet: decideAccessProfileGet,
}}

func decideAccessProfileGet(profiles map[string]AccessProfile, id string) (AccessProfile, bool) {
	profile, ok := profiles[id]
	if !ok {
		return AccessProfile{}, false
	}
	return cloneAccessProfile(profile), true
}

func decideAccessProfileList(profiles map[string]AccessProfile) []AccessProfile {
	items := make([]AccessProfile, 0, len(profiles))
	for _, profile := range profiles {
		items = append(items, cloneAccessProfile(profile))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items
}

type managedClientListRow struct {
	managedMCPToken
	BindingRevision uint64                         `json:"binding_revision"`
	Capabilities    *clientAccessCapabilitiesValue `json:"capabilities,omitempty"`
}

func decideManagedClientList(clients []managedMCPToken, bundle authSnapshot, owner, writer, control bool, now int64) []managedClientListRow {
	inventory := make([]managedClientListRow, 0, len(clients))
	for _, client := range clients {
		var capabilities *clientAccessCapabilitiesValue
		if client.TokenKind != "oauth_refresh" && client.TokenKind != "legacy_ctl" {
			value := clientAccessCapabilities(bundle, client.ID, owner, writer, control, now)
			capabilities = &value
		}
		inventory = append(inventory, managedClientListRow{client, client.BindingRevision, capabilities})
	}
	return inventory
}

type clientAccessReadResult struct {
	Access       clientAccessValue
	Capabilities clientAccessCapabilitiesValue
	Failure      *clientAccessError
}

func decideClientAccessRead(bundle authSnapshot, id string, now int64, writer, inspect bool) clientAccessReadResult {
	current, failure := clientAccessCurrent(bundle, id, now)
	if failure != nil {
		return clientAccessReadResult{Failure: failure}
	}
	return clientAccessReadResult{Access: current, Capabilities: clientAccessCapabilities(bundle, id, true, writer, inspect, now)}
}

type instructionReadResult struct {
	Set    InstructionSet
	Sets   []InstructionSet
	Status int
}

// decideInstructionGet is pure: the executor supplies the observed snapshot.
func decideInstructionGet(set InstructionSet, exists bool) instructionReadResult {
	if !exists {
		return instructionReadResult{Status: http.StatusNotFound}
	}
	return instructionReadResult{Set: set, Status: http.StatusOK}
}

func (s *Server) executeInstructionGet(id string) instructionReadResult {
	set, exists := s.namedInstructionSetSnapshot(id)
	return decideInstructionGet(set, exists)
}
func (s *Server) executeInstructionDefault(_ string) instructionReadResult {
	return instructionReadResult{Set: s.instructionSetSnapshot(), Status: http.StatusOK}
}

func (s *Server) executeInstructionList(_ string) instructionReadResult {
	defaultSet := s.instructionSetSnapshot()
	s.instructionSetsMu.RLock()
	named := cloneInstructionSets(s.instructionSets)
	s.instructionSetsMu.RUnlock()
	return decideInstructionList(defaultSet, named)
}

func decideInstructionList(defaultSet InstructionSet, named map[string]InstructionSet) instructionReadResult {
	items := make([]InstructionSet, 1, len(named)+1)
	items[0] = defaultSet
	for _, set := range named {
		items = append(items, set)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return instructionReadResult{Sets: items, Status: http.StatusOK}
}

func (s *Server) executeRegisteredOperation(r *http.Request, operationID, argument string) instructionReadResult {
	for _, op := range operationRegistry {
		if op.ID == operationID {
			if op.execute == nil {
				return instructionReadResult{Status: http.StatusForbidden}
			}
			if r == nil || authorizeToolAction(r, op.Target, op.Tool, map[string]any{"action": op.Action}) != nil {
				return instructionReadResult{Status: http.StatusForbidden}
			}
			return op.execute(s, argument)
		}
	}
	return instructionReadResult{Status: http.StatusNotImplemented}
}

func (s *Server) visibleOperations(r *http.Request, target string) []OperationDefinition {
	visible := make([]OperationDefinition, 0, len(operationRegistry))
	if target != "control:hub" || r == nil || !(s.authenticatedAdminCookie(r) ||
		(s.cfg.CtlToken != "" && tokenMatches(r, s.cfg.CtlToken) && s.legacyCtlTokenAllowed()) || s.requestHasAdminRole(r)) {
		return visible
	}
	for _, op := range operationRegistry {
		if op.clientRead != nil || op.clientList != nil || op.profileList != nil || op.profileGet != nil {
			continue
		}
		if authorizeToolAction(r, op.Target, op.Tool, map[string]any{"action": op.Action}) == nil {
			visible = append(visible, op)
		}
	}
	return visible
}
