package hub

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Machine identity is an observation of the existing enrolled physical pin.
// It never grants access and never invents a child relationship from a name.
func machineParentForTarget(target string, agents map[string]Agent) string {
	switch {
	case strings.HasPrefix(target, "shell:"):
		return target
	case strings.HasPrefix(target, "file:"):
		return "shell:" + strings.TrimPrefix(target, "file:")
	case strings.HasPrefix(target, "control:") && target != "control:hub":
		return "shell:" + strings.TrimPrefix(target, "control:")
	default:
		child, ok := agents[target]
		if !ok || firstString(child.Meta, "child_ref") == "" {
			return ""
		}
		return firstString(child.Meta, "parent_server_id")
	}
}
func machineIdentityForTarget(target string, agents map[string]Agent) string {
	parent := machineParentForTarget(target, agents)
	host, ok := agents[parent]
	if !ok || !strings.HasPrefix(parent, "shell:") || !truthyAny(host.Meta["approved"]) {
		return ""
	}
	return fullTargetIdentityFromAgents(parent, agents)
}
func (s *Server) taskMachineIdentityLocked(target string) string {
	return machineIdentityForTarget(target, targetAgentMap(s.publicAgentsLocked(nil)))
}

type machineObservation struct {
	Agent                     Agent
	Source, Lifecycle, NodeID string
	PhysicalID                string
	HubBuild                  int
	CatalogObserved           bool
	CatalogComplete           bool
	CatalogFresh              bool
}

func machineBuild(value any) int {
	n := intFromAny(value)
	if f, ok := value.(float64); ok && f != float64(n) {
		return 0
	}
	if n <= 0 || n > 1e9 {
		return 0
	}
	return n
}

func machineBuildOrNull(value any) any {
	build := machineBuild(value)
	if build == 0 {
		return nil
	}
	return build
}

func localMachinePinMatches(a *Agent, pin map[string]string) bool {
	return a != nil && pin["server_id"] != "" && pin["server_id"] == firstString(a.Meta, "server_id") &&
		pin["fingerprint"] != "" && pin["fingerprint"] == firstString(a.Meta, "fingerprint")
}

func localMachineShellBuild(a *Agent, pin map[string]string) int {
	if !localMachinePinMatches(a, pin) {
		return 0
	}
	return machineBuild(a.Meta["build_version"])
}

func machineStatusReason(o machineObservation, available bool) string {
	switch o.Agent.Status {
	case "awaiting_approval":
		return "Подключение ждёт одобрения администратора."
	case "disabled":
		return "Узел отключён. Выполнение задач недоступно."
	case "draining":
		return "Узел завершает работу и не принимает новые задачи."
	case "auth_required":
		return "Для подключения требуется вход."
	case "failed":
		return "Ошибка подключения. Узел не сообщил подробностей."
	case "online":
		if !available {
			return "Узел на связи, но маршрут к исполнителю недоступен."
		}
		if o.Agent.LastSeen > 0 {
			return ""
		}
	case "offline", "stale":
		if o.Agent.LastSeen > 0 {
			if o.Lifecycle == nodeStateReady && o.Source == "authenticated_membership" {
				return "Истёк срок подтверждения связи с узлом."
			}
			if o.Agent.Status == "stale" {
				return "Давно не было ответа. Текущую версию подтвердить нельзя."
			}
			return "Узел не отвечает."
		}
	}
	return "Связь с узлом не подтверждена."
}

func observedMachineID(o machineObservation) (string, bool) {
	if id := machineIdentityForTarget(o.Agent.AgentID, map[string]Agent{o.Agent.AgentID: o.Agent}); id != "" {
		return id, true
	}
	// Unverified registrations remain separate rows. This ID labels a registry
	// record, not a physical machine; callers must retain identity_verified=false.
	sum := sha256.Sum256([]byte("gptadmin-registration-v1\x00" + o.Agent.AgentID))
	return fmt.Sprintf("r%x", sum[:]), false
}
func machineCatalogKnown(meta map[string]any) bool {
	value, present := meta["mcp_agents"]
	if !present || value == nil {
		return false
	}
	switch value.(type) {
	case []any, []map[string]any:
		return true
	}
	return false
}
func machineAgentCopy(a Agent) Agent {
	out := a
	out.Meta = map[string]any{}
	for _, key := range []string{"approved", "server_id", "fingerprint", "hostname", "parent_server_id", "child_ref", "enabled", "membership_catalog_status", "build_version"} {
		if value, present := a.Meta[key]; present {
			out.Meta[key] = value
		}
	}
	if machineCatalogKnown(a.Meta) {
		children := []any{}
		for _, raw := range sliceValue(a.Meta["mcp_agents"]) {
			item := mapValue(raw)
			child := map[string]any{}
			for _, key := range []string{"ref", "name", "transport", "enabled"} {
				if value, present := item[key]; present {
					child[key] = value
				}
			}
			health := mapValue(item["health"])
			protocol := mapValue(health["protocol"])
			process := mapValue(health["process"])
			safeProtocol := map[string]any{"state": firstString(protocol, "state")}
			if value, present := protocol["tools_count"]; present {
				safeProtocol["tools_count"] = value
			}
			child["health"] = map[string]any{"protocol": safeProtocol, "process": map[string]any{"state": firstString(process, "state")}}
			children = append(children, child)
		}
		out.Meta["mcp_agents"] = children
	}
	if health := mapValue(a.Meta["health"]); len(health) > 0 {
		protocol := mapValue(health["protocol"])
		process := mapValue(health["process"])
		out.Meta["health"] = map[string]any{"protocol": map[string]any{"state": firstString(protocol, "state"), "tools_count": protocol["tools_count"]}, "process": map[string]any{"state": firstString(process, "state")}}
	}
	return out
}

// Membership state and lease are authoritative, independently of registry heartbeats.
func membershipMachineState(m nodeMember, now time.Time) (string, bool, bool) {
	status := "offline"
	switch m.State {
	case nodeStateJoining:
		status = "awaiting_approval"
	case nodeStateDisabled:
		status = "disabled"
	case nodeStateDraining:
		status = "draining"
	case nodeStateReady:
		if m.LeaseExpires.After(now) {
			status = "online"
		}
	}
	complete := m.ExecutorCatalogSet && m.CatalogFresh
	return status, complete, complete && status == "online"
}
func (s *Server) adminMachineObservations() ([]machineObservation, map[string]Agent) {
	return s.machineObservationsWithPhysicalID("")
}

func (s *Server) machineObservationsWithPhysicalID(physicalID string) ([]machineObservation, map[string]Agent) {
	// Membership and runtime have different locks. Copy membership first, and
	// never hold both while projecting the inventory.
	members := []nodeMember{}
	s.membershipMu.Lock()
	copyMember := func(m *nodeMember) {
		if m != nil {
			c := *m
			c.ExecutorMeta = cloneMap(m.ExecutorMeta)
			c.ExecutorCatalog = append([]nodeExecutorDescriptor(nil), m.ExecutorCatalog...)
			members = append(members, c)
		}
	}
	if s.membership != nil {
		for _, m := range s.membership.Nodes {
			copyMember(m)
		}
	} else if s.membershipView != nil {
		for _, m := range s.membershipView.Nodes {
			copyMember(m)
		}
	}
	s.membershipMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	observations := []machineObservation{}
	registered := map[string]Agent{}
	for _, a := range s.publicAgentsLocked(nil) {
		registered[a.AgentID] = machineAgentCopy(a)
	}
	for _, a := range s.agents {
		if a == nil || !strings.HasPrefix(a.AgentID, "shell:") {
			continue
		}
		copy := machineAgentCopy(*a)
		if copy.Status == "online" {
			copy.Status = s.agentLifecycleStatusLocked(copy.LastSeen)
		}
		catalogStatus := firstString(copy.Meta, "membership_catalog_status")
		known := machineCatalogKnown(copy.Meta)
		complete := known && catalogStatus != "incomplete"
		// A remote registration can claim arbitrary metadata; only an exact
		// match with an in-process executor pin is proof of locality.
		localPhysicalID := ""
		hubBuild := 0
		pin := s.localExecutors[copy.AgentID]
		if localMachinePinMatches(a, pin) {
			localPhysicalID = physicalID
			hubBuild = machineBuild(BuildVersion)
		}
		observations = append(observations, machineObservation{Agent: copy, Source: "registry", Lifecycle: copy.Status, PhysicalID: localPhysicalID, HubBuild: hubBuild, CatalogObserved: known || catalogStatus == "incomplete", CatalogComplete: complete, CatalogFresh: complete && copy.Status == "online"})
	}
	now := s.now()
	for _, m := range members {
		if !strings.HasPrefix(m.Name, "shell:") {
			continue
		}
		meta := cloneMap(m.ExecutorMeta)
		if meta == nil {
			meta = map[string]any{}
		}
		// The local writer does not send itself a heartbeat. Match its pin,
		// never just the target name, before using this process's observations.
		pin := s.localExecutors[m.Name]
		if pin["server_id"] != "" && pin["fingerprint"] != "" &&
			firstNonEmpty(m.LocalID, m.NodeID) == pin["server_id"] &&
			(m.LocalFingerprint == pin["fingerprint"] || m.LocalFingerprint == "" && m.NodeID == s.authLocalID) {
			m.HubBuildVersion = machineBuild(BuildVersion)
			meta["build_version"] = localMachineShellBuild(s.agents[m.Name], pin)
		}
		meta["server_id"], meta["fingerprint"] = m.LocalID, m.LocalFingerprint
		meta["approved"] = m.KeyHash != "" && m.State != nodeStateJoining && m.LocalID != "" && m.LocalFingerprint != ""
		if m.ExecutorCatalogSet {
			meta["mcp_agents"] = nodeExecutorCatalogMaps(m.ExecutorCatalog)
		}
		status, complete, fresh := membershipMachineState(m, now)
		seen := float64(0)
		if !m.LastSeen.IsZero() {
			seen = float64(m.LastSeen.UnixNano()) / 1e9
		}
		a := machineAgentCopy(Agent{AgentID: m.Name, Name: strings.TrimPrefix(m.Name, "shell:"), Kind: "virtual_shell", Transport: "node", Status: status, LastSeen: seen, Meta: meta})
		observations = append(observations, machineObservation{Agent: a, Source: "authenticated_membership", Lifecycle: m.State, NodeID: m.NodeID, HubBuild: m.HubBuildVersion, CatalogObserved: m.ExecutorCatalogSet, CatalogComplete: complete, CatalogFresh: fresh})
	}
	return observations, registered
}

func projectAdminMachines(observations []machineObservation, registered map[string]Agent, now float64) ([]map[string]any, map[string]string) {
	groups := map[string][]machineObservation{}
	verified := map[string]bool{}
	for _, o := range observations {
		id, ok := observedMachineID(o)
		groups[id] = append(groups[id], o)
		verified[id] = ok
	}
	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	targetMachines := map[string]string{}
	for target := range registered {
		host, ok := registered[machineParentForTarget(target, registered)]
		if !ok || !strings.HasPrefix(host.AgentID, "shell:") {
			continue
		}
		id, _ := observedMachineID(machineObservation{Agent: host})
		if _, present := groups[id]; present {
			targetMachines[target] = id
		}
	}
	rows := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		candidates := groups[id]
		sort.SliceStable(candidates, func(i, j int) bool {
			if candidates[i].Agent.LastSeen != candidates[j].Agent.LastSeen {
				return candidates[i].Agent.LastSeen > candidates[j].Agent.LastSeen
			}
			if candidates[i].Agent.AgentID != candidates[j].Agent.AgentID {
				return candidates[i].Agent.AgentID < candidates[j].Agent.AgentID
			}
			return candidates[i].Source < candidates[j].Source
		})
		current := candidates[0]
		// Prefer membership for authority, not merely the newest liveness pulse.
		for _, o := range candidates {
			if o.Source == "authenticated_membership" {
				current = o
				break
			}
		}
		host := current.Agent
		// Catalog evidence is independent of route liveness. An observation
		// without a catalog must not hide an accepted complete observation;
		// a newer explicitly incomplete catalog must remain incomplete.
		catalog := machineObservation{}
		for _, o := range candidates {
			if !o.CatalogObserved {
				continue
			}
			if !catalog.CatalogObserved || o.Agent.LastSeen == catalog.Agent.LastSeen && !o.CatalogComplete && catalog.CatalogComplete {
				catalog = o
			}
		}
		catalogFresh := catalog.CatalogFresh && host.Status == "online"
		authority := map[string]machineObservation{}
		for _, o := range candidates {
			if o.Source == "authenticated_membership" {
				if _, exists := authority[o.Agent.AgentID]; !exists {
					authority[o.Agent.AgentID] = o
				}
			}
		}
		aliasMap := map[string]map[string]any{}
		nodeSet := map[string]bool{}
		for _, o := range candidates {
			a := o.Agent
			if _, exists := aliasMap[a.AgentID]; !exists {
				status, source := a.Status, o.Source
				if member, ok := authority[a.AgentID]; ok {
					status, source = member.Agent.Status, member.Source
				}
				aliasMap[a.AgentID] = map[string]any{"target": a.AgentID, "status": status, "last_seen": a.LastSeen, "source": source, "current": a.AgentID == host.AgentID}
			}
			if o.NodeID != "" {
				nodeSet[o.NodeID] = true
			}
		}
		aliasIDs := make([]string, 0, len(aliasMap))
		for name := range aliasMap {
			aliasIDs = append(aliasIDs, name)
		}
		sort.Strings(aliasIDs)
		aliases := make([]map[string]any, 0, len(aliasIDs))
		for _, name := range aliasIDs {
			aliases = append(aliases, aliasMap[name])
		}
		targets := []string{}
		for target, machine := range targetMachines {
			if machine == id {
				targets = append(targets, target)
			}
		}
		sort.Strings(targets)
		nodes := []string{}
		for node := range nodeSet {
			nodes = append(nodes, node)
		}
		sort.Strings(nodes)
		children := map[string]map[string]any{}
		for _, a := range registered {
			ref := firstString(a.Meta, "child_ref")
			if ref == "" || firstString(a.Meta, "parent_server_id") == "" || targetMachines[a.AgentID] != id {
				continue
			}
			existing := children[ref]
			if existing != nil {
				oldPrimary := firstString(existing, "parent_target") == host.AgentID
				newPrimary := firstString(a.Meta, "parent_server_id") == host.AgentID
				oldSeen, _ := existing["observed_at"].(float64)
				if oldPrimary && !newPrimary || oldPrimary == newPrimary && (oldSeen > a.LastSeen || oldSeen == a.LastSeen && firstString(existing, "target") <= a.AgentID) {
					continue
				}
			}
			protocol := mapValue(mapValue(a.Meta["health"])["protocol"])
			children[ref] = map[string]any{"ref": ref, "target": a.AgentID, "parent_target": firstString(a.Meta, "parent_server_id"), "name": a.Name, "transport": a.Transport, "registered": true, "configured": false, "protocol_state": firstString(protocol, "state"), "status": a.Status, "observed_at": a.LastSeen}
		}
		validCatalog := catalog.CatalogComplete
		configured, enabled := 0, 0
		seenRefs := map[string]bool{}
		for _, raw := range sliceValue(catalog.Agent.Meta["mcp_agents"]) {
			item := mapValue(raw)
			ref := firstString(item, "ref")
			if ref == "" || seenRefs[ref] {
				validCatalog = false
				continue
			}
			seenRefs[ref] = true
			configured++
			active, ok := item["enabled"].(bool)
			if !ok {
				validCatalog = false
			}
			if active {
				enabled++
			}
			child := children[ref]
			if child == nil {
				child = map[string]any{"registered": false}
				children[ref] = child
			}
			health := mapValue(item["health"])
			protocol := mapValue(health["protocol"])
			process := mapValue(health["process"])
			child["ref"] = ref
			child["configured_target"], child["configured_parent_target"] = "mcp:"+host.AgentID+":"+ref, host.AgentID
			if firstString(child, "target") == "" {
				child["target"], child["parent_target"] = "mcp:"+host.AgentID+":"+ref, host.AgentID
			}
			child["name"], child["transport"] = firstNonEmpty(firstString(item, "name"), ref), firstString(item, "transport")
			child["configured"], child["enabled"], child["observed_at"] = true, active, catalog.Agent.LastSeen
			child["protocol_state"], child["process_state"] = firstString(protocol, "state"), firstString(process, "state")
			if n, present := protocol["tools_count"]; present && intFromAny(n) >= 0 && firstString(protocol, "state") == "ready" {
				child["tools_count"] = intFromAny(n)
			}
		}
		counts := map[string]any{"configured": nil, "enabled": nil, "registered": 0, "ready": 0, "failed": 0, "auth_required": 0}
		countsComplete := map[string]any{"configured": validCatalog, "enabled": validCatalog, "registered": true, "ready": catalogFresh, "failed": catalogFresh, "auth_required": catalogFresh}
		if validCatalog {
			counts["configured"], counts["enabled"] = configured, enabled
		}
		refs := make([]string, 0, len(children))
		for ref := range children {
			refs = append(refs, ref)
		}
		sort.Strings(refs)
		sources := make([]map[string]any, 0, len(refs))
		for _, ref := range refs {
			child := children[ref]
			state := firstString(child, "protocol_state")
			if child["registered"] == true {
				counts["registered"] = counts["registered"].(int) + 1
			}
			switch {
			case child["enabled"] == false:
				child["status"] = "disabled"
			case host.Status != "online":
				child["status"] = host.Status
			case state == "auth_required":
				child["status"] = "auth_required"
				counts["auth_required"] = counts["auth_required"].(int) + 1
			case state == "failed" || child["process_state"] == "exited":
				child["status"] = "failed"
				counts["failed"] = counts["failed"].(int) + 1
			case state == "ready":
				child["status"] = "ready"
				counts["ready"] = counts["ready"].(int) + 1
			default:
				child["status"] = "unknown"
				countsComplete["ready"], countsComplete["failed"], countsComplete["auth_required"] = false, false, false
			}
			child["machine_id"] = id
			sources = append(sources, child)
		}
		available := targetMachines[host.AgentID] == id
		if !verified[id] {
			_, available = registered[host.AgentID]
		}
		row := map[string]any{"machine_id": id, "name": firstNonEmpty(host.Name, firstString(host.Meta, "hostname"), strings.TrimPrefix(host.AgentID, "shell:")), "hostname": firstString(host.Meta, "hostname"), "identity_verified": verified[id], "identity_source": "approved_physical_pin", "primary_target": host.AgentID, "primary_available": available, "aliases": aliases, "targets": targets, "node_ids": nodes, "status": host.Status, "status_source": current.Source, "lifecycle": current.Lifecycle, "last_seen": host.LastSeen, "observed_at": now, "children": sources, "counts": counts, "counts_complete": countsComplete, "catalog": map[string]any{"complete": validCatalog, "fresh": catalogFresh, "source": catalog.Source, "observed_at": catalog.Agent.LastSeen}}
		row["hub_build_version"] = machineBuildOrNull(current.HubBuild)
		row["shell_build_version"] = machineBuildOrNull(host.Meta["build_version"])
		row["status_reason"] = machineStatusReason(current, available)
		if !verified[id] {
			row["identity_source"] = "unverified_registration"
		}
		if host.LastSeen > 0 {
			row["age_seconds"] = max(float64(0), now-host.LastSeen)
		}
		if verified[id] {
			for _, o := range candidates {
				if o.Agent.AgentID == host.AgentID && o.PhysicalID != "" {
					row["physical_machine_id"] = o.PhysicalID
					break
				}
			}
		}
		rows = append(rows, row)
	}
	return rows, targetMachines
}

func (s *Server) adminMachines(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !s.canManageMachineInventory(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "machine inventory requires unscoped administrator access"})
		return
	}
	observations, registered := s.machineObservationsWithPhysicalID(localPhysicalMachineID())
	now := nowFloat()
	rows, targets := projectAdminMachines(observations, registered, now)
	s.mu.Lock()
	targetBuild := machineBuildOrNull(s.shellRuntimeSettingsLocked()["desired_build_version"])
	s.mu.Unlock()
	verified, completeCatalogs := 0, 0
	for _, row := range rows {
		row["target_build_version"] = targetBuild
		if row["identity_verified"] == true {
			verified++
		}
		if mapValue(row["catalog"])["complete"] == true {
			completeCatalogs++
		}
	}
	targetIDs := make([]string, 0, len(registered))
	for target := range registered {
		targetIDs = append(targetIDs, target)
	}
	sort.Strings(targetIDs)
	accessTargets := make([]map[string]any, 0, len(targetIDs))
	for _, target := range targetIDs {
		agent := registered[target]
		entry := map[string]any{"server_id": target, "name": agent.Name, "status": agent.Status}
		if parent := firstString(agent.Meta, "parent_server_id"); parent != "" {
			entry["parent_server_id"] = parent
		}
		if machine := targets[target]; machine != "" {
			entry["machine_id"] = machine
		}
		accessTargets = append(accessTargets, entry)
	}
	out := map[string]any{"schema": "gptadmin.machines/v1", "observed_at": now, "machines": rows, "target_to_machine": targets, "targets": accessTargets, "coverage": map[string]any{"scope": "local_registry_and_enrolled_membership", "complete": true, "target_catalog_complete": true, "total_records": len(rows), "verified_machines": verified, "unverified_registrations": len(rows) - verified, "complete_catalogs": completeCatalogs}}
	if path := s.machineDisplayPath(); path != "" {
		var display machineDisplayState
		if err := readAccessStateJSON(path, machineDisplayLimit, &display); err == nil {
			applyMachineDisplay(rows, display)
			out["display_revision"] = display.Revision
		}
	}
	writeJSON(w, http.StatusOK, out)
}
