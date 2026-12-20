package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

const nodeExecutorCatalogLimit = 256
const nodeHeartbeatBodyLimit = 256 << 10

func (s *Server) nodeCatalogOwner(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !s.ownerMayGrantFullInspection(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if s.writerRedirect(w, r) {
		return
	}
	var input map[string]string
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	name, id, ref, owner := input["name"], input["local_id"], input["ref"], input["owner_profile_id"]
	if id == "" || owner == "" || ref == "" || strings.TrimSpace(ref) != ref || strings.ContainsAny(ref, ":/\\") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if s.replyAccessStateUnavailable(w, r, s.refreshAccessState()) {
		return
	}
	status := s.pinCatalogOwner(name, id, ref, owner)
	writeJSON(w, status, map[string]bool{"ok": status == http.StatusOK})
}

func (s *Server) pinCatalogOwner(name, id, ref, owner string) int {
	if id == "" || owner == "" || ref == "" || strings.TrimSpace(ref) != ref || strings.ContainsAny(ref, ":/\\") {
		return http.StatusBadRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.membershipMu.Lock()
	defer s.membershipMu.Unlock()
	parent := s.agents[name]
	if parent == nil || !truthyAny(parent.Meta["approved"]) || parent.Status == "awaiting_approval" || s.localExecutors[name] != nil || firstString(parent.Meta, "server_id") != id || s.accessProfiles[owner].ID != owner {
		return http.StatusForbidden
	}
	matched := false
	for _, member := range s.membership.Nodes {
		if member.Name == name && member.State != nodeStateDisabled {
			if matched || (member.LocalID != "" && member.LocalID != id) {
				return http.StatusConflict
			}
			matched = true
		}
	}
	if !matched {
		return http.StatusForbidden
	}
	previous := parent.Meta["membership_catalog_owners"]
	owners := map[string]any{}
	for key, value := range mapValue(previous) {
		owners[key] = value
	}
	for _, raw := range sliceValue(parent.Meta["mcp_agents"]) {
		child := mapValue(raw)
		if firstString(child, "ref") == ref && firstString(child, "owner_profile_id") != owner {
			return http.StatusConflict
		}
	}
	if owners[ref] == owner {
		return http.StatusOK
	}
	if _, exists := owners[ref]; exists || len(owners) >= 1024 {
		return http.StatusConflict
	}
	owners[ref] = owner
	parent.Meta["membership_catalog_owners"] = owners
	if err := s.saveRegistryStateLocked(); err != nil {
		parent.Meta["membership_catalog_owners"] = previous
		return http.StatusInternalServerError
	}
	return http.StatusOK
}

// Only the writer's authenticated installation request can reserve ownership.
// A retry must name the same owner, even after an interrupted installation.
func (s *Server) reserveInstallOwner(r *http.Request, target, tool string, args map[string]any) int {
	if tool != "mcp_manage" || args["action"] != "upsert" || !strings.HasPrefix(target, "control:") || s.membership == nil || !s.ownerMayGrantFullInspection(r) {
		return http.StatusOK
	}
	config := mapValue(args["config"])
	owner := firstString(config, "owner_profile_id")
	if owner == "" {
		return http.StatusOK
	}
	name := "shell:" + strings.TrimPrefix(target, "control:")
	s.mu.Lock()
	parent := s.agents[name]
	local := s.localExecutors[name] != nil
	var id string
	if parent != nil {
		id = firstString(parent.Meta, "server_id")
	}
	s.mu.Unlock()
	if local || parent == nil {
		return http.StatusOK
	}
	if s.ordered != nil && s.ordered.writable() != nil {
		return http.StatusConflict
	}
	if err := s.refreshAccessState(); err != nil {
		return http.StatusServiceUnavailable
	}
	return s.pinCatalogOwner(name, id, firstString(config, "ref"), owner)
}

// The wire format intentionally has no endpoint, credentials or tool schemas.
type nodeExecutorDescriptor struct {
	Ref                     string `json:"ref"`
	Name                    string `json:"name,omitempty"`
	Transport               string `json:"transport,omitempty"`
	Enabled                 bool   `json:"enabled"`
	ChildTaskPollOnly       bool   `json:"child_task_poll_only,omitempty"`
	OwnerProfileID          string `json:"owner_profile_id,omitempty"`
	ConnectionMode          string `json:"connection_mode,omitempty"`
	ConnectionScopesVersion int    `json:"connection_scopes_version,omitempty"`
	ConnectionInstance      string `json:"connection_instance,omitempty"`
	ManagedStdioOwner       bool   `json:"managed_stdio_owner,omitempty"`
	ManagedStdioPlatform    bool   `json:"managed_stdio_platform,omitempty"`
	ConfigDigest            string `json:"catalog_config_digest,omitempty"`
	CatalogDigest           string `json:"catalog_digest,omitempty"`
	ProtocolState           string `json:"protocol_state,omitempty"`
	ToolsCount              *int   `json:"tools_count,omitempty"`
	ProcessState            string `json:"process_state,omitempty"`
}

func decodeNodeExecutorCatalog(raw json.RawMessage, counts map[string]int) ([]nodeExecutorDescriptor, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var items []nodeExecutorDescriptor
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&items); err != nil || items == nil {
		return nil, errors.New("executor_catalog must be a complete descriptor array")
	}
	if len(items) > nodeExecutorCatalogLimit {
		return nil, errors.New("executor_catalog descriptor limit exceeded")
	}
	seen := map[string]bool{}
	for i := range items {
		item := &items[i]
		if n, ok := counts[item.Ref]; ok {
			item.ToolsCount = &n
		}
		if item.ToolsCount != nil && *item.ToolsCount < 0 {
			return nil, errors.New("invalid catalog tool count")
		}
		if item.Ref == "" || strings.TrimSpace(item.Ref) != item.Ref || strings.ContainsAny(item.Ref, ":/\\") || seen[item.Ref] {
			return nil, errors.New("invalid or duplicate executor catalog ref")
		}
		seen[item.Ref] = true
		for _, value := range []string{item.Ref, item.Name, item.Transport, item.OwnerProfileID, item.ConnectionMode, item.ConnectionInstance, item.ConfigDigest, item.CatalogDigest, item.ProtocolState, item.ProcessState} {
			if len(value) > 256 || strings.ContainsAny(value, "\x00\r\n") {
				return nil, errors.New("executor catalog field limit exceeded")
			}
		}
		if item.ConnectionScopesVersion < 0 {
			return nil, errors.New("invalid connection scopes version")
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Ref < items[j].Ref })
	return items, nil
}

func nodeExecutorCatalogMaps(items []nodeExecutorDescriptor) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		raw, _ := json.Marshal(item)
		descriptor := map[string]any{}
		_ = json.Unmarshal(raw, &descriptor)
		delete(descriptor, "tools_count")
		delete(descriptor, "protocol_state")
		delete(descriptor, "process_state")
		if item.ProtocolState != "" || item.ProcessState != "" {
			protocol := map[string]any{"state": item.ProtocolState}
			if item.ToolsCount != nil && item.ProtocolState == "ready" {
				protocol["tools_count"] = *item.ToolsCount
			}
			descriptor["health"] = map[string]any{"protocol": protocol, "process": map[string]any{"state": item.ProcessState}}
		}
		out = append(out, descriptor)
	}
	return out
}

// Only the in-process installed executor can supply the member's catalog.
// Missing metadata means not initialized, never an authoritative empty list.
func (s *Server) localNodeExecutorCatalog() (json.RawMessage, map[string]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var parent *Agent
	for id := range s.localExecutors {
		candidate := s.agents[id]
		if candidate == nil || !truthyAny(candidate.Meta["approved"]) {
			continue
		}
		if parent != nil {
			return nil, nil, errors.New("multiple local executor catalogs")
		}
		parent = candidate
	}
	if parent == nil {
		return nil, nil, nil
	}
	raw, present := parent.Meta["mcp_agents"]
	if !present {
		return nil, nil, nil
	}
	descriptors := sliceValue(raw)
	if len(descriptors) > nodeExecutorCatalogLimit {
		return nil, nil, errors.New("executor catalog descriptor limit exceeded")
	}
	items := make([]nodeExecutorDescriptor, 0, len(descriptors))
	counts := make(map[string]int)
	for _, value := range descriptors {
		m := mapValue(value)
		health := mapValue(m["health"])
		protocol := mapValue(health["protocol"])
		if protocol["tools_count"] != nil && firstString(protocol, "state") == "ready" {
			counts[firstString(m, "ref")] = intFromAny(protocol["tools_count"])
		}
		items = append(items, nodeExecutorDescriptor{
			Ref: firstString(m, "ref"), Name: firstString(m, "name"), Transport: firstString(m, "transport"), Enabled: truthyAny(m["enabled"]),
			ChildTaskPollOnly: truthyAny(m["child_task_poll_only"]), OwnerProfileID: firstString(m, "owner_profile_id"), ConnectionMode: firstString(m, "connection_mode"),
			ConnectionScopesVersion: intFromAny(m["connection_scopes_version"]), ConnectionInstance: firstString(m, "connection_instance"),
			ManagedStdioOwner: truthyAny(m["managed_stdio_owner"]), ManagedStdioPlatform: truthyAny(m["managed_stdio_platform"]),
			ConfigDigest: firstString(m, "catalog_config_digest"), CatalogDigest: firstString(m, "catalog_digest"),
			ProtocolState: firstString(mapValue(health["protocol"]), "state"), ProcessState: firstString(mapValue(health["process"]), "state"),
		})
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return nil, nil, err
	}
	if _, err = decodeNodeExecutorCatalog(encoded, counts); err != nil {
		return nil, nil, err
	}
	if len(encoded) > nodeHeartbeatBodyLimit-2048 {
		return nil, nil, errors.New("executor catalog byte limit exceeded")
	}
	return encoded, counts, nil
}

// Lock order matches registry readers: registry first, then membership.
// Revocation cannot race registry publication.
// Names are taken solely from the authenticated enrollment, never the body.
func (s *Server) applyNodeExecutorCatalog(member *nodeMember, items []nodeExecutorDescriptor) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.membershipMu.Lock()
	defer s.membershipMu.Unlock()
	current := s.membership.Nodes[member.NodeID]
	if current == nil || current.KeyHash != member.KeyHash || current.Name != member.Name || current.State == nodeStateDisabled {
		return false, errors.New("executor catalog member no longer authorized")
	}
	member = current

	parent := s.agents[member.Name]
	if parent == nil && s.localExecutors[member.Name] == nil {
		// A membership-only Node has no legacy registry parent to hold its
		// catalog. The join grant and pinned LocalID are the owner fence;
		// only owner-free descriptors can cross this route because there is
		// no existing profile-to-child mapping to authorize a personal MCP.
		if member.LocalID == "" {
			return false, nil
		}
		for _, item := range items {
			if item.OwnerProfileID != "" {
				return false, errors.New("route-only executor catalog cannot claim an owner profile")
			}
		}
		oldJSON, _ := json.Marshal(member.ExecutorCatalog)
		newJSON, _ := json.Marshal(items)
		changed := !member.ExecutorCatalogSet || !bytes.Equal(oldJSON, newJSON) || (items == nil && member.CatalogFresh)
		member.ExecutorCatalogSet = true
		if items != nil {
			member.ExecutorCatalog = append([]nodeExecutorDescriptor(nil), items...)
			member.CatalogFresh = true
		} else {
			// Preserve the last known descriptors for diagnostics, but make
			// the catalog unavailable until a complete heartbeat returns.
			member.CatalogFresh = false
		}
		if !changed {
			return false, nil
		}
		if err := s.persistMembershipStateLocked(s.membership); err != nil {
			return false, err
		}
		return true, nil
	}
	if parent == nil || !truthyAny(parent.Meta["approved"]) || parent.Status == "awaiting_approval" || s.localExecutors[member.Name] != nil {
		return false, errors.New("executor catalog requires an existing approved remote parent")
	}
	if member.LocalID != "" && firstString(parent.Meta, "server_id") != member.LocalID {
		return false, errors.New("executor catalog parent identity mismatch")
	}
	if items == nil {
		if firstString(parent.Meta, "membership_catalog_status") != "incomplete" {
			previous := parent.Meta["membership_catalog_status"]
			parent.Meta["membership_catalog_status"] = "incomplete"
			if err := s.saveRegistryStateLocked(); err != nil {
				parent.Meta["membership_catalog_status"] = previous
				return false, err
			}
		}
		return false, nil
	}
	// Keep owner tombstones across removals. A descriptor heartbeat is not an
	// administrative owner provisioning or transfer operation.
	owners := map[string]any{}
	for ref, owner := range mapValue(parent.Meta["membership_catalog_owners"]) {
		owners[ref] = owner
	}
	for _, value := range sliceValue(parent.Meta["mcp_agents"]) {
		m := mapValue(value)
		if owner := firstString(m, "owner_profile_id"); owner != "" {
			owners[firstString(m, "ref")] = owner
		}
	}
	if len(owners) > 1024 {
		return false, errors.New("executor catalog owner history limit exceeded")
	}
	for _, item := range items {
		expected := firstString(owners, item.Ref)
		if item.OwnerProfileID != expected {
			return false, fmt.Errorf("executor catalog owner mapping differs for %s", item.Ref)
		}
	}
	next := nodeExecutorCatalogMaps(items)
	oldJSON, _ := json.Marshal(parent.Meta["mcp_agents"])
	newJSON, _ := json.Marshal(next)
	if bytes.Equal(oldJSON, newJSON) && firstString(parent.Meta, "membership_catalog_status") == "complete" {
		return false, nil
	}
	oldMeta := parent.Meta
	meta := map[string]any{}
	for k, v := range oldMeta {
		meta[k] = v
	}
	meta["mcp_agents"] = next
	meta["membership_catalog_owners"] = owners
	meta["membership_catalog_status"] = "complete"
	parent.Meta = meta
	if err := s.saveRegistryStateLocked(); err != nil {
		parent.Meta = oldMeta
		return false, err
	}
	return true, nil
}
