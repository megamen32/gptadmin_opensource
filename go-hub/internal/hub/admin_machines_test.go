package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func adminMachinesHTTP(t *testing.T, s *Server) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/admin/api/machines", nil)
	r.Header.Set("Authorization", "Bearer compact-admin")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("machines HTTP %d: %s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["schema"] != "gptadmin.machines/v1" {
		t.Fatalf("machine projection missing: %v", sortedOAuthKeys(body))
	}
	return body
}
func seedMachineAgent(s *Server, target, id, fp string, seen float64, approved bool) {
	s.agents[target] = &Agent{AgentID: target, Name: "same hostname", Kind: "virtual_shell", Transport: "long_poll", Status: "online", LastSeen: seen,
		Meta: map[string]any{"approved": approved, "server_id": id, "fingerprint": fp, "hostname": "same"}}
}
func machineRows(t *testing.T, out map[string]any) []any {
	t.Helper()
	rows, ok := out["machines"].([]any)
	if !ok {
		t.Fatal("machines absent")
	}
	return rows
}
func machineByTarget(t *testing.T, out map[string]any, target string) map[string]any {
	t.Helper()
	for _, v := range machineRows(t, out) {
		row := mapValue(v)
		for _, a := range sliceValue(row["aliases"]) {
			if firstString(mapValue(a), "target") == target {
				return row
			}
		}
	}
	t.Fatalf("target absent: %s", target)
	return nil
}
func TestAdminMachinesVerifiedIdentityAliasesAndRestart(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{CtlToken: "compact-admin", ConfigDir: dir, RegistryStateFile: dir + "/registry.json"})
	now := nowFloat()
	s.mu.Lock()
	seedMachineAgent(s, "shell:before", "physical-a", "fp-a", now-10, true)
	seedMachineAgent(s, "shell:renamed", "physical-a", "fp-a", now, true)
	seedMachineAgent(s, "shell:other", "physical-b", "fp-b", now, true)
	s.agents["file:renamed"] = &Agent{AgentID: "file:renamed", Kind: "virtual_file", Status: "online"}
	s.agents["control:renamed"] = &Agent{AgentID: "control:renamed", Kind: "virtual_control", Status: "online"}
	if err := s.saveRegistryStateLocked(); err != nil {
		t.Fatal(err)
	}
	s.mu.Unlock()
	out := adminMachinesHTTP(t, s)
	if len(machineRows(t, out)) != 2 {
		t.Fatalf("one physical machine counted for each surface or hostname glued: %d", len(machineRows(t, out)))
	}
	before := machineByTarget(t, out, "shell:before")
	renamed := machineByTarget(t, out, "shell:renamed")
	if before["machine_id"] != renamed["machine_id"] || renamed["primary_target"] != "shell:renamed" || renamed["identity_verified"] != true {
		t.Fatalf("verified rename not represented: %v", renamed)
	}
	id := firstString(renamed, "machine_id")
	if id == "" || id == "shell:renamed" {
		t.Fatal("route name used as physical identity")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = New(Config{CtlToken: "compact-admin", ConfigDir: dir, RegistryStateFile: dir + "/registry.json"})
	defer s.Close()
	if machineByTarget(t, adminMachinesHTTP(t, s), "shell:renamed")["machine_id"] != id {
		t.Fatal("machine identity changed after restart")
	}
}
func TestAdminMachinesNeverMergeUnverifiedRegistrations(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	now := nowFloat()
	s.mu.Lock()
	seedMachineAgent(s, "shell:trusted", "physical", "fp", now, true)
	seedMachineAgent(s, "shell:unapproved", "physical", "fp", now, false)
	seedMachineAgent(s, "shell:legacy-one", "", "", now, true)
	seedMachineAgent(s, "shell:legacy-two", "", "", now, true)
	s.mu.Unlock()
	out := adminMachinesHTTP(t, s)
	if len(machineRows(t, out)) != 4 {
		t.Fatal("unverified registration or identical hostname was merged")
	}
	ids := map[string]bool{}
	for _, v := range machineRows(t, out) {
		row := mapValue(v)
		id := firstString(row, "machine_id")
		if id == "" || ids[id] {
			t.Fatalf("ambiguous registration ID %q", id)
		}
		ids[id] = true
	}
	if machineByTarget(t, out, "shell:unapproved")["identity_verified"] != false {
		t.Fatal("unapproved identity claimed verification")
	}
}
func TestAdminMachinesCatalogCountsAndNoConfigurationPayload(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	now := nowFloat()
	s.mu.Lock()
	seedMachineAgent(s, "shell:full", "full", "fp-full", now, true)
	seedMachineAgent(s, "shell:unknown", "unknown", "fp-unknown", now, true)
	children := []any{}
	for _, v := range []struct {
		ref, state string
		enabled    bool
	}{{"ok", "ready", true}, {"broken", "failed", true}, {"login", "auth_required", true}, {"off", "ready", false}} {
		children = append(children, map[string]any{"ref": v.ref, "name": v.ref, "enabled": v.enabled, "transport": "stdio", "command": "PRIVATE_COMMAND", "env": map[string]any{"TOKEN": "PRIVATE_SECRET"}, "health": map[string]any{"protocol": map[string]any{"state": v.state, "tools_count": 9}}})
	}
	s.agents["shell:full"].Meta["mcp_agents"] = children
	s.mu.Unlock()
	out := adminMachinesHTTP(t, s)
	row := machineByTarget(t, out, "shell:full")
	counts := mapValue(row["counts"])
	for key, want := range map[string]float64{"configured": 4, "enabled": 3, "registered": 3, "ready": 1, "failed": 1, "auth_required": 1} {
		if counts[key] != want {
			t.Errorf("%s=%v want%v", key, counts[key], want)
		}
	}
	if mapValue(row["catalog"])["complete"] != true {
		t.Fatal("complete catalog not declared")
	}
	unknown := machineByTarget(t, out, "shell:unknown")
	if mapValue(unknown["catalog"])["complete"] != false || mapValue(unknown["counts"])["configured"] != nil {
		t.Fatalf("missing catalog became confirmed zero: %v", unknown)
	}
	data, _ := json.Marshal(out)
	if strings.Contains(string(data), "PRIVATE_COMMAND") || strings.Contains(string(data), "PRIVATE_SECRET") || strings.Contains(string(data), "\"env\"") {
		t.Fatal("machine inventory leaked executable configuration")
	}
}
func TestTaskMachineIdentityRecordedAtAdmissionAndNeverBackfilled(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{CtlToken: "compact-admin", ConfigDir: dir, RegistryStateFile: dir + "/registry.json"})
	now := nowFloat()
	s.mu.Lock()
	seedMachineAgent(s, "shell:one", "physical-original", "fp-original", now, true)
	s.agents["shell:one"].Meta["mcp_agents"] = []any{map[string]any{"ref": "tool", "enabled": true, "transport": "stdio"}}
	s.mu.Unlock()
	first := s.enqueueRelay("mcp:shell:one:tool", "tools/call", map[string]any{"name": "echo"})
	out := compactJobsHTTP(t, s, "task_id="+first)
	oldID := firstString(mapValue(compactJobItems(t, out)[0]), "machine_id")
	if oldID == "" {
		t.Fatal("authenticated physical identity not captured at task admission")
	}
	seedCompactTasks(t, s, &shellJob{ID: "legacy-no-machine", Server: "one", Status: "completed", CreatedAt: now - 5, DoneAt: now - 1})
	s.mu.Lock()
	seedMachineAgent(s, "shell:one", "physical-reinstalled", "fp-reinstalled", now+1, true)
	s.agents["shell:one"].Meta["mcp_agents"] = []any{map[string]any{"ref": "tool", "enabled": true, "transport": "stdio"}}
	if err := s.saveRegistryStateLocked(); err != nil {
		t.Fatal(err)
	}
	s.mu.Unlock()
	second := s.enqueueRelay("mcp:shell:one:tool", "tools/call", map[string]any{"name": "echo"})
	before := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "task_id="+first))[0])
	after := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "task_id="+second))[0])
	if before["machine_id"] != oldID || firstString(after, "machine_id") == "" || after["machine_id"] == oldID {
		t.Fatal("task identity was reconstructed from a renamed/reinstalled current route")
	}
	seedCompactTasks(t, s, &shellJob{ID: "legacy-recorded", Server: "one", MachineID: oldID, Status: "completed", CreatedAt: now - 4, DoneAt: now - 1})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = New(Config{CtlToken: "compact-admin", ConfigDir: dir, RegistryStateFile: dir + "/registry.json"})
	defer s.Close()
	// ADR 0005: neither undelivered route survives a Server restart.
	for _, id := range []string{first, second} {
		if len(compactJobItems(t, compactJobsHTTP(t, s, "task_id="+id))) != 0 {
			t.Fatal("Server retained an undelivered command")
		}
	}
	if mapValue(compactJobItems(t, compactJobsHTTP(t, s, "task_id=legacy-recorded"))[0])["machine_id"] != oldID {
		t.Fatal("restart changed historical machine identity")
	}
	legacy := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "task_id=legacy-no-machine"))[0])
	if legacy["machine_id"] != nil || legacy["machine_identity_source"] != "not_recorded" {
		t.Fatal("legacy task acquired a present-day identity")
	}
}

func TestAdminMachinesUnverifiedRoutesKeepExplicitOwnership(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	s.mu.Lock()
	seedMachineAgent(s, "shell:legacy", "", "", nowFloat(), true)
	s.agents["file:legacy"] = &Agent{AgentID: "file:legacy", Kind: "virtual_file", Status: "online"}
	s.agents["control:legacy"] = &Agent{AgentID: "control:legacy", Kind: "virtual_control", Status: "online"}
	s.agents["unusual-child"] = &Agent{AgentID: "unusual-child", Kind: "mcp", Status: "online", Meta: map[string]any{"parent_server_id": "shell:legacy", "child_ref": "exact"}}
	s.mu.Unlock()
	out := adminMachinesHTTP(t, s)
	row := machineByTarget(t, out, "shell:legacy")
	id := firstString(row, "machine_id")
	if row["identity_verified"] != false {
		t.Fatal("unverified legacy record claimed physical verification")
	}
	targets := mapValue(out["target_to_machine"])
	for _, target := range []string{"shell:legacy", "file:legacy", "control:legacy", "unusual-child"} {
		if targets[target] != id {
			t.Errorf("explicit target %s has no registration ownership: %v", target, targets[target])
		}
	}
	if targets["mcp:shell:legacy:invented"] != nil {
		t.Fatal("invented child was inferred from a prefix")
	}
	s.mu.Lock()
	captured := machineIdentityForTarget("unusual-child", targetAgentMap(s.publicAgentsLocked(nil)))
	s.mu.Unlock()
	if captured != "" {
		t.Fatal("presentation ownership was mistaken for a verified physical pin")
	}
}
func TestAdminMachinesCompleteAccessTargetsAndReadOnlyView(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	s.mu.Lock()
	seedMachineAgent(s, "shell:one", "physical", "fp", nowFloat(), true)
	s.mu.Unlock()
	out := adminMachinesHTTP(t, s)
	targets := sliceValue(out["targets"])
	if len(targets) == 0 || mapValue(out["coverage"])["target_catalog_complete"] != true {
		t.Fatal("complete explicit access target snapshot unavailable")
	}
	found := false
	for _, raw := range targets {
		if firstString(mapValue(raw), "server_id") == "shell:one" {
			found = true
		}
	}
	if !found {
		t.Fatal("shell target missing from access snapshot")
	}
	s.mu.Lock()
	jobs := len(s.shellJobs) + len(s.relayJobs)
	s.mu.Unlock()
	if jobs != 0 {
		t.Fatal("GET executed a discovery task")
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api/machines", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous machine inventory HTTP %d", w.Code)
	}
}

func TestMembershipMachineState(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		name, state, status             string
		lease                           time.Time
		set, fresh, complete, wantFresh bool
	}{
		{"ready", nodeStateReady, "online", now.Add(time.Second), true, true, true, true},
		{"expired", nodeStateReady, "offline", now, true, true, true, false},
		{"disabled", nodeStateDisabled, "disabled", now.Add(time.Second), true, true, true, false},
		{"incomplete", nodeStateReady, "online", now.Add(time.Second), true, false, false, false},
		{"missing", nodeStateReady, "online", now.Add(time.Second), false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, complete, fresh := membershipMachineState(nodeMember{State: tc.state, LeaseExpires: tc.lease, ExecutorCatalogSet: tc.set, CatalogFresh: tc.fresh}, now)
			if status != tc.status || complete != tc.complete || fresh != tc.wantFresh {
				t.Fatalf("got %s/%t/%t want %s/%t/%t", status, complete, fresh, tc.status, tc.complete, tc.wantFresh)
			}
		})
	}
}

func TestAdminMachineProjectionSeparatesAuthorityAndCatalog(t *testing.T) {
	agent := func(name, status string, seen float64) Agent {
		return Agent{AgentID: name, Name: "same", Status: status, Meta: map[string]any{"approved": true, "server_id": "physical", "fingerprint": "fp"}}
	}
	registry := machineObservation{Agent: agent("shell:current", "online", 200), Source: "registry", CatalogObserved: true, CatalogComplete: true, CatalogFresh: true}
	registry.Agent.Meta["mcp_agents"] = []any{map[string]any{"ref": "ready", "enabled": true, "health": map[string]any{"protocol": map[string]any{"state": "ready"}}}}
	member := machineObservation{Agent: agent("shell:current", "disabled", 100), Source: "authenticated_membership", Lifecycle: nodeStateDisabled}
	rows, _ := projectAdminMachines([]machineObservation{registry, member}, map[string]Agent{registry.Agent.AgentID: registry.Agent}, 300)
	if len(rows) != 1 || rows[0]["status"] != "disabled" || mapValue(rows[0]["catalog"])["complete"] != true || mapValue(rows[0]["catalog"])["fresh"] != false {
		t.Fatalf("authority or catalog lost: %v", rows)
	}
	for _, alias := range sliceValue(rows[0]["aliases"]) {
		if mapValue(alias)["status"] != "disabled" {
			t.Fatalf("alias contradicts membership: %v", alias)
		}
	}
	member.Agent.Status, member.Agent.LastSeen, member.Lifecycle = "online", 250, nodeStateReady
	rows, _ = projectAdminMachines([]machineObservation{registry, member}, map[string]Agent{registry.Agent.AgentID: registry.Agent}, 300)
	if len(rows) != 1 || mapValue(rows[0]["catalog"])["complete"] != true || mapValue(rows[0]["counts"])["configured"] != 1 {
		t.Fatalf("heartbeat discarded accepted catalog: %v", rows)
	}
	incomplete := machineObservation{Agent: agent("shell:current", "online", 225), Source: "registry", CatalogObserved: true}
	rows, _ = projectAdminMachines([]machineObservation{registry, member, incomplete}, map[string]Agent{registry.Agent.AgentID: registry.Agent}, 300)
	if len(rows) != 1 || mapValue(rows[0]["catalog"])["complete"] != false || mapValue(rows[0]["counts"])["configured"] != nil {
		t.Fatalf("stale catalog overwrote incomplete evidence: %v", rows)
	}
}

func TestAdminMachinesHostnameRenameDoesNotChangeInstallations(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	now := nowFloat()
	s.mu.Lock()
	seedMachineAgent(s, "shell:standalone", "install-a", "fp-a", now, true)
	seedMachineAgent(s, "shell:full", "install-b", "fp-b", now, true)
	s.agents["shell:standalone"].Name = "Operator label A"
	s.agents["shell:full"].Name = "Operator label B"
	s.mu.Unlock()

	before := adminMachinesHTTP(t, s)
	if len(machineRows(t, before)) != 2 {
		t.Fatal("shared hostname merged separate installations")
	}
	s.mu.Lock()
	for _, target := range []string{"shell:standalone", "shell:full"} {
		s.agents[target].Meta["hostname"] = "new-hostname"
	}
	s.mu.Unlock()
	after := adminMachinesHTTP(t, s)
	if len(machineRows(t, after)) != 2 {
		t.Fatal("rename changed installation count")
	}
	for _, target := range []string{"shell:standalone", "shell:full"} {
		old, updated := machineByTarget(t, before, target), machineByTarget(t, after, target)
		if old["machine_id"] != updated["machine_id"] || old["name"] != updated["name"] {
			t.Fatalf("hostname rename changed identity or display name for %s", target)
		}
		if old["hostname"] != "same" || updated["hostname"] != "new-hostname" {
			t.Errorf("%s hostname not reported independently: %v -> %v", target, old["hostname"], updated["hostname"])
		}
	}
}
