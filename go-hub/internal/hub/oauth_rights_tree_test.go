package hub

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// oauthRightsRequest carries one profile and the scopes of the connection.
func oauthRightsRequest(profile AccessProfile, scope string) *http.Request {
	return requestWithAccessProfile(requestWithAuthClaims(&http.Request{}, map[string]any{"scope": scope}), profile)
}

// treeMachines is a fleet of three verified machines.
func treeMachines() map[string]Agent {
	agents := map[string]Agent{}
	for _, name := range []string{"node-44", "node-100", "mac"} {
		for _, target := range []string{"shell:" + name, "file:" + name} {
			agents[target] = Agent{AgentID: target, Name: name, Kind: "virtual_shell", Status: "online", Meta: map[string]any{
				"approved": true, "server_id": name, "fingerprint": name + "-key", "filesystem_acl_version": 1,
			}}
		}
	}
	return agents
}

func TestOAuthConsentRejectsReplacingSharedProfile(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	for target, agent := range treeMachines() {
		a := agent
		s.agents[target] = &a
	}
	s.accessProfiles["shared"] = AccessProfile{ID: "shared", Name: "Shared", Version: 1}
	id := oauthMachineIdentity("shell:node-44", treeMachines())
	form := url.Values{"rights_save": {"shared"}, "rights_files": {oauthFilesRead}, "rights_commands": {"off"}, "rights_where": {"all"}, "machine_" + id: {"on"}}
	valid := copyOAuthForm(form)
	valid.Set("rights_save", "new")
	if _, err := s.oauthTreeGrant(valid, "gptadmin.read gptadmin.exec"); err != nil {
		t.Fatalf("valid separate grant rejected: %v", err)
	}
	if _, err := s.oauthTreeGrant(form, "gptadmin.read gptadmin.exec"); err == nil {
		t.Fatal("consent must not replace a shared profile")
	}
}

func TestOAuthConsentRequiresFutureMachineConfirmation(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	form := url.Values{"rights_new_machines": {"on"}, "rights_files": {oauthFilesRead}}
	if _, err := s.oauthTreeGrant(form, "gptadmin.read"); err == nil {
		t.Fatal("future fleet must require explicit confirmation")
	}
	form.Set("future_machines_ack", "on")
	if _, err := s.oauthTreeGrant(form, "gptadmin.read"); err != nil {
		t.Fatalf("confirmed future fleet refused: %v", err)
	}
}

func TestOAuthConsentSummaryDistinguishesDelegation(t *testing.T) {
	root := []string{"/safe"}
	profile := AccessProfile{ID: "caller", Name: "Caller", Version: 1, AllowedTargets: []string{"hub"}, AllowedTools: []string{"access_clients"}}
	reader := AccessProfile{ID: "reader", Name: "Reader", Version: 1, AccessMode: accessModeReadonly, AllowedTargets: []string{"shell:one"}, TargetIdentities: map[string]string{"shell:one": "one"}, ReadRoots: &root}
	profiles := map[string]AccessProfile{"caller": profile, "reader": reader}
	client := oauthClientMetadata{ProfileID: "caller", Onboarded: true}
	if got := oauthCurrentRights(client, profiles, nil); !strings.Contains(got, "не управляет") {
		t.Fatal("profile alone must not imply delegation")
	}
	client.Delegate = &oauthDelegation{}
	if got := oauthCurrentRights(client, profiles, nil); !strings.Contains(got, "выдача прав недоступна") {
		t.Fatal("view/revoke-only delegation must not imply issuing")
	}
	client.Delegate = &oauthDelegation{ProfileID: "reader", ProfileVersion: 1}
	if got := oauthCurrentRights(client, profiles, nil); !strings.Contains(got, "выдача в рамках профиля") || !strings.Contains(got, "Reader") {
		t.Fatal("delegation ceiling is missing from summary")
	}
}

// allow is the single question of every table line: does the gate let this
// call through?
func allow(r *http.Request, target, tool, action string) bool {
	args := map[string]any{}
	if action != "" {
		args["action"] = action
	}
	return authorizeToolAction(r, target, tool, args) == nil
}

// The rights tree the owner agreed on (2026-12-12): one rule for every
// machine, new machines on demand, a separate rule for one machine. The
// table is the contract between the rights screen and the gate.
func TestOAuthRightsTreeIsEnforcedPerMachine(t *testing.T) {
	// A machine is addressed through its shell target for commands and files.
	const (
		s44, s100        = "shell:node-44", "shell:node-100"
		mac              = "shell:mac"
		edit, read, none = oauthFilesEdit, oauthFilesRead, oauthFilesNone
	)
	agents := treeMachines()
	machine := func(name string, rule oauthMachineRule) oauthMachineGrant {
		return oauthMachineGrant{Identity: oauthMachineIdentity("shell:"+name, agents), Rule: rule}
	}
	serverRule := oauthMachineRule{Commands: true, Files: edit}
	readRule := oauthMachineRule{Files: read}
	for _, tc := range []struct {
		name       string
		spec       oauthRightsSpec
		newMachine bool
		want       map[string]bool
	}{
		{
			name: "owner's example: servers run commands, the Mac only reads one folder",
			spec: oauthRightsSpec{Name: "Дерево", Top: serverRule,
				Machines: []oauthMachineGrant{machine("node-44", serverRule), machine("node-100", serverRule),
					machine("mac", oauthMachineRule{Files: read, Folders: []string{"/Users/user/Documents"}})}},
			want: map[string]bool{
				s44 + "|shell_exec|": true, s44 + "|file_editor|str_replace": true, s44 + "|file_editor|create": true, s44 + "|file_transfer|upload_begin": true,
				s100 + "|shell_exec|": true, s100 + "|file_editor|str_replace": true,
				mac + "|file_editor|view": true, mac + "|system_inspect|read_file": true, mac + "|file_transfer|stat": true,
				mac + "|file_editor|str_replace": false, mac + "|file_editor|create": false, mac + "|file_transfer|upload_begin": false,
				mac + "|shell_exec|": false, "shell:other|shell_exec|": false,
			},
		},
		{
			name: "new machines follow the rule; a machine can be excluded from it",
			spec: oauthRightsSpec{Name: "Флот", Top: serverRule, NewMachines: true,
				Machines: []oauthMachineGrant{machine("node-44", serverRule), machine("mac", oauthMachineRule{Files: none})}},
			newMachine: true,
			want: map[string]bool{
				s44 + "|shell_exec|": true, s44 + "|file_editor|str_replace": true,
				mac + "|shell_exec|": false, mac + "|file_editor|view": false, mac + "|file_transfer|stat": false,
				"shell:new|shell_exec|": true, "shell:new|file_editor|str_replace": true,
			},
		},
		{
			name: "a machine can get more than the rule",
			spec: oauthRightsSpec{Name: "Шире", Top: readRule, NewMachines: true,
				Machines: []oauthMachineGrant{machine("node-44", serverRule), machine("node-100", readRule)}},
			newMachine: true,
			want: map[string]bool{
				s44 + "|shell_exec|": true, s44 + "|file_editor|str_replace": true,
				s100 + "|shell_exec|": false, s100 + "|file_editor|view": true, s100 + "|file_editor|str_replace": false,
				"shell:new|shell_exec|": false, "shell:new|file_editor|view": true, "shell:new|file_editor|str_replace": false,
			},
		},
		{
			name: "reading only everywhere stays a read-only connection",
			spec: oauthRightsSpec{Name: "Чтение", Top: readRule, Machines: []oauthMachineGrant{machine("node-44", readRule)}},
			want: map[string]bool{
				s44 + "|shell_exec|": false, s44 + "|file_editor|view": true, s44 + "|file_editor|str_replace": false,
				s44 + "|file_transfer|upload_begin": false, "hub|access_clients|list": false,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile, err := oauthRightsProfile(tc.spec, agents)
			if err != nil {
				t.Fatal(err)
			}
			s := New(Config{ConfigDir: t.TempDir()})
			for target, agent := range agents {
				copied := agent
				s.agents[target] = &copied
			}
			if tc.newMachine {
				for _, target := range []string{"shell:new", "file:new"} {
					s.agents[target] = &Agent{AgentID: target, Name: "new", Kind: "virtual_shell", Status: "online", Meta: map[string]any{
						"approved": true, "server_id": "new", "fingerprint": "new-key", "filesystem_acl_version": 1}}
				}
			}
			r := oauthRightsRequest(s.resolveAccessProfileTargets(profile), "gptadmin.read gptadmin.exec")
			for call, want := range tc.want {
				target, tool, action := splitCall(call)
				if got := allow(r, target, tool, action); got != want {
					t.Errorf("%s %s %s: allowed = %v, want %v", target, tool, action, got, want)
				}
			}
		})
	}
}

func splitCall(call string) (target, tool, action string) {
	target, call, _ = strings.Cut(call, "|")
	tool, action, _ = strings.Cut(call, "|")
	return target, tool, action
}

// Managing other connections is the first line of the tree and is independent
// of the machine rules.
func TestOAuthRightsTreeManageConnections(t *testing.T) {
	agents := treeMachines()
	spec := oauthRightsSpec{Name: "Управление", Top: oauthMachineRule{Files: oauthFilesRead}, Manage: true,
		Machines: []oauthMachineGrant{{Identity: oauthMachineIdentity("shell:node-44", agents), Rule: oauthMachineRule{Files: oauthFilesRead}}}}
	profile, err := oauthRightsProfile(spec, agents)
	if err != nil {
		t.Fatal(err)
	}
	r := oauthRightsRequest(profile, "gptadmin.read gptadmin.exec")
	if !allow(r, "hub", "access_clients", "list") {
		t.Fatal("the connection cannot manage other connections")
	}
	spec.Manage = false
	profile, _ = oauthRightsProfile(spec, agents)
	if allow(oauthRightsRequest(profile, "gptadmin.read gptadmin.exec"), "hub", "access_clients", "list") {
		t.Fatal("the connection manages other connections without the right")
	}
}

// The builder is pure and refuses what the model cannot keep apart.
func TestOAuthRightsProfileRefusesWhatItCannotEnforce(t *testing.T) {
	agents := treeMachines()
	withFolders := oauthMachineRule{Commands: true, Files: oauthFilesEdit, Folders: []string{"/srv"}}
	for _, tc := range []struct {
		name string
		spec oauthRightsSpec
	}{
		{"commands cannot be limited to folders", oauthRightsSpec{Top: withFolders, Machines: []oauthMachineGrant{{Identity: oauthMachineIdentity("shell:node-44", agents), Rule: withFolders}}}},
		{"commands on a folder machine as an override", oauthRightsSpec{Top: oauthMachineRule{Files: oauthFilesEdit}, NewMachines: true,
			Machines: []oauthMachineGrant{{Identity: oauthMachineIdentity("shell:mac", agents), Rule: withFolders}}}},
		{"commands without file editing", oauthRightsSpec{Top: oauthMachineRule{Commands: true, Files: oauthFilesRead}, Machines: []oauthMachineGrant{{Identity: oauthMachineIdentity("shell:node-44", agents), Rule: oauthMachineRule{Commands: true, Files: oauthFilesRead}}}}},
		{"commands without any file access", oauthRightsSpec{Top: oauthMachineRule{Commands: true}, Machines: []oauthMachineGrant{{Identity: oauthMachineIdentity("shell:node-44", agents), Rule: oauthMachineRule{Commands: true}}}}},
		{"an unknown machine", oauthRightsSpec{Top: oauthMachineRule{Files: oauthFilesEdit}, Machines: []oauthMachineGrant{{Identity: "ghost", Rule: oauthMachineRule{Files: oauthFilesEdit}}}}},
		{"folders without a file level", oauthRightsSpec{Top: oauthMachineRule{Folders: []string{"/srv"}}, Machines: []oauthMachineGrant{{Identity: oauthMachineIdentity("shell:node-44", agents), Rule: oauthMachineRule{Folders: []string{"/srv"}}}}}},
		{"a relative folder", oauthRightsSpec{Top: oauthMachineRule{Files: oauthFilesRead, Folders: []string{"srv"}}, Machines: []oauthMachineGrant{{Identity: oauthMachineIdentity("shell:node-44", agents), Rule: oauthMachineRule{Files: oauthFilesRead, Folders: []string{"srv"}}}}}},
		{"an unknown file level", oauthRightsSpec{Top: oauthMachineRule{Files: "write"}, Machines: []oauthMachineGrant{{Identity: oauthMachineIdentity("shell:node-44", agents), Rule: oauthMachineRule{Files: "write"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := oauthRightsProfile(tc.spec, agents); err == nil {
				t.Fatal("the builder accepted a tree it cannot enforce")
			}
		})
	}
}

// A machine without folders keeps all its files and its commands while
// another machine of the same connection is limited to folders: the folder
// limit is per machine, and the queue policy follows it.
func TestOAuthRightsTreeFoldersArePerMachine(t *testing.T) {
	agents := treeMachines()
	rule := oauthMachineRule{Files: oauthFilesRead, Folders: []string{"/Users/user/Documents"}}
	spec := oauthRightsSpec{Name: "Папки", Top: oauthMachineRule{Commands: true, Files: oauthFilesEdit},
		Machines: []oauthMachineGrant{{Identity: oauthMachineIdentity("shell:node-44", agents), Rule: oauthMachineRule{Commands: true, Files: oauthFilesEdit}}, {Identity: oauthMachineIdentity("shell:mac", agents), Rule: rule}}}
	profile, err := oauthRightsProfile(spec, agents)
	if err != nil {
		t.Fatal(err)
	}
	r := oauthRightsRequest(profile, "gptadmin.read gptadmin.exec")
	if policy, err := filesystemACLForRequest(r, "shell:mac", "file_editor", map[string]any{"action": "view"}); err != nil ||
		policy == nil || policy.ReadRoots == nil || len(*policy.ReadRoots) != 1 || (*policy.ReadRoots)[0] != "/Users/user/Documents" || policy.WriteRoots != nil {
		t.Fatalf("the Mac did not get its own read-only folder: %+v %v", policy, err)
	}
	if policy, err := filesystemACLForRequest(r, "shell:node-44", "file_editor", map[string]any{"action": "view"}); err != nil || policy != nil {
		t.Fatalf("the server without folders must not get a folder policy: %+v %v", policy, err)
	}
	if _, err := filesystemACLForRequest(r, "shell:other", "file_editor", map[string]any{"action": "view"}); err == nil {
		t.Fatal("a machine outside the tree received a filesystem policy")
	}
}

// parseOAuthRightsTree is pure: the tree the owner filled in, table-driven.
func TestParseOAuthRightsTree(t *testing.T) {
	form := url.Values{
		"rights_manage": {"on"}, "rights_commands": {"on"}, "rights_files": {oauthFilesEdit}, "rights_where": {"all"},
		"machine_a": {"on"}, "machine_b": {"on"}, "machine_c": {"on"},
		"own_c": {"on"}, "m_c_commands": {"off"}, "m_c_files": {oauthFilesRead}, "m_c_where": {"folders"}, "m_c_folders": {"/Users/user/Documents\n"},
		"m_a_commands": {"off"},
	}
	spec, err := parseOAuthRightsTree(form, []string{"a", "b", "c", "d"})
	if err != nil {
		t.Fatal(err)
	}
	want := oauthRightsSpec{Manage: true, Top: oauthMachineRule{Commands: true, Files: oauthFilesEdit}, Machines: []oauthMachineGrant{
		{"a", oauthMachineRule{Commands: true, Files: oauthFilesEdit}},
		{"b", oauthMachineRule{Commands: true, Files: oauthFilesEdit}},
		{"c", oauthMachineRule{Files: oauthFilesRead, Folders: []string{"/Users/user/Documents"}}},
	}}
	if spec.Manage != want.Manage || !reflect.DeepEqual(spec.Top, want.Top) || spec.NewMachines || len(spec.Machines) != 3 {
		t.Fatalf("spec = %+v, want %+v", spec, want)
	}
	own := spec.Machines[2]
	if own.Identity != "c" || own.Rule.Commands || own.Rule.Files != oauthFilesRead || len(own.Rule.Folders) != 1 {
		t.Fatalf("the separate rule of machine c = %+v", own)
	}
	// A machine that only looks different (own unchecked) keeps the rule.
	if !reflect.DeepEqual(spec.Machines[0].Rule, spec.Top) {
		t.Fatal("a machine without its own rule lost the rule of the tree")
	}
	for _, tc := range []struct {
		name   string
		change func(form url.Values)
	}{
		{"nothing selected", func(f url.Values) {
			for _, k := range []string{"machine_a", "machine_b", "machine_c"} {
				f.Del(k)
			}
		}},
		{"folders without a path", func(f url.Values) { f.Set("m_c_folders", "") }},
		{"commands without file editing", func(f url.Values) { f.Set("rights_files", oauthFilesRead) }},
		{"a relative folder", func(f url.Values) { f.Set("m_c_folders", "Documents") }},
		{"commands limited to folders", func(f url.Values) { f.Set("m_c_commands", "on") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := copyOAuthForm(form)
			tc.change(changed)
			if _, err := parseOAuthRightsTree(changed, []string{"a", "b", "c"}); err == nil {
				t.Fatal("an unenforceable tree was accepted")
			}
		})
	}
	// Only the new machines is a valid tree.
	only := url.Values{"rights_new_machines": {"on"}, "rights_files": {oauthFilesRead}}
	spec, err = parseOAuthRightsTree(only, nil)
	if err != nil || !spec.NewMachines {
		t.Fatalf("new machines only: %+v %v", spec, err)
	}
}

// A profile is used through the facade tools of the Hub: reading goes through
// "ro", commands, editing and the management of other connections need "exec".
// A tree that grants nothing of the kind must not hand out "exec".
func TestOAuthRightsTreeGrantsTheFacadeItsRulesNeed(t *testing.T) {
	agents := treeMachines()
	edit, read := oauthMachineRule{Commands: true, Files: oauthFilesEdit}, oauthMachineRule{Files: oauthFilesRead}
	server := oauthMachineGrant{Identity: oauthMachineIdentity("shell:node-44", agents)}
	for _, tc := range []struct {
		name           string
		spec           oauthRightsSpec
		exec, readonly bool
	}{
		{"commands on a machine", oauthRightsSpec{Top: edit, Machines: []oauthMachineGrant{server}}, true, false},
		{"editing without commands", oauthRightsSpec{Top: oauthMachineRule{Files: oauthFilesEdit}, Machines: []oauthMachineGrant{server}}, true, false},
		{"reading only", oauthRightsSpec{Top: read, Machines: []oauthMachineGrant{server}}, false, true},
		{"managing other connections while reading", oauthRightsSpec{Top: read, Manage: true, Machines: []oauthMachineGrant{server}}, true, false},
		{"the new machines only", oauthRightsSpec{Top: read, NewMachines: true}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.spec.Machines) != 0 {
				tc.spec.Machines[0].Rule = tc.spec.Top
			}
			profile, err := oauthRightsProfile(tc.spec, agents)
			if err != nil {
				t.Fatal(err)
			}
			r := requestWithAccessProfile(requestWithAuthClaims(&http.Request{}, map[string]any{"scope": "gptadmin.read gptadmin.exec"}), profile)
			for _, tool := range []string{"exec", "ro", "discover", "schema"} {
				if want := tool != "exec" || tc.exec; profileAllowsTool(r, tool) != want {
					t.Errorf("facade %q allowed = %v, want %v (allowed tools: %v)", tool, !want, want, profile.AllowedTools)
				}
			}
			if mode := requestAccessMode(r); (mode == accessModeReadonly) != tc.readonly {
				t.Errorf("access mode = %q, readonly = %v", mode, tc.readonly)
			}
		})
	}
}

// Managing other connections keeps its ceiling from the earlier screen: the
// owner may name the one approved read-only profile within which this
// connection applies rights to other connections and issues new ones.
func TestOAuthRightsTreeDelegateProfile(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: "pw", OAuthClientSecret: "secret"})
	agents := treeMachines()
	for target, agent := range agents {
		copied := agent
		s.agents[target] = &copied
	}
	server := oauthMachineIdentity("shell:node-44", agents)
	roots := []string{"/srv/project"}
	reader := AccessProfile{ID: "reader", Name: "Только чтение", Version: 1, AccessMode: accessModeReadonly, AllowedTargets: []string{"hub", "shell:node-44"},
		AllowedTools: []string{"file_editor"}, ReadRoots: &roots, TargetIdentities: map[string]string{"shell:node-44": server}}
	wide := AccessProfile{ID: "wide", Name: "Весь флот", Version: 2, AccessMode: accessModeReadonly, AllowedTargets: []string{"*"}, AllowedTools: []string{"file_editor"},
		ApprovedFleet: true, ReadRoots: &roots, TargetIdentities: map[string]string{"shell:node-44": server}}
	if _, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profiles["reader"], profiles["wide"] = reader, wide
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The screen offers exactly the profiles that can be delegated.
	choices := oauthTreeDelegateChoices(map[string]AccessProfile{"reader": reader, "wide": wide})
	if !strings.Contains(choices, `value="reader:1"`) || !strings.Contains(choices, "Только чтение (версия 1)") || !strings.Contains(choices, `value="wide:2"`) {
		t.Fatalf("delegable profiles on the screen: %s", choices)
	}
	tree := url.Values{oauthTreeManage: {"on"}, "rights_commands": {"on"}, "rights_files": {oauthFilesEdit}, "rights_where": {"all"},
		"machine_" + server: {"on"}, oauthTreeDelegate: {"reader:1"}}
	for _, tc := range []struct {
		name, change string
		refused      bool
		wantID       string
		wantRevision int64
	}{
		{"the named profile", "", false, "reader", 1},
		{"nothing named: see and revoke only", "clear", false, "", 0},
		{"a stale revision", "reader:2", true, "", 0},
		{"fleet profile after explicit owner consent", "wide:2", false, "wide", 2},
		{"an unknown profile", "ghost:1", true, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			form := copyOAuthForm(tree)
			switch tc.change {
			case "clear":
				form.Del(oauthTreeDelegate)
			case "":
			default:
				form.Set(oauthTreeDelegate, tc.change)
			}
			grant, err := s.oauthTreeGrant(form, "gptadmin.read gptadmin.exec")
			if tc.refused {
				if !errors.Is(err, errOAuthTreeDelegate) {
					t.Fatalf("delegation %q: err = %v, want the delegation rule", tc.change, err)
				}
				return
			}
			if err != nil || grant.Delegate == nil {
				t.Fatalf("delegation %q: grant = %+v, %v", tc.change, grant, err)
			}
			if grant.Delegate.ProfileID != tc.wantID || grant.Delegate.ProfileVersion != tc.wantRevision {
				t.Fatalf("delegation %q = %+v, want %s revision %d", tc.change, grant.Delegate, tc.wantID, tc.wantRevision)
			}
		})
	}
	// A delegated profile without the right to manage is refused.
	form := copyOAuthForm(tree)
	form.Del(oauthTreeManage)
	if _, err := s.oauthTreeGrant(form, "gptadmin.read gptadmin.exec"); !errors.Is(err, errOAuthTreeDelegate) {
		t.Fatalf("a delegated profile without management: %v", err)
	}
}

func TestOAuthConsentExplainsMissingDelegationAndHasBottomSummary(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: "pw", OAuthClientSecret: "secret"})
	defer s.Close()
	page := s.renderOAuthRightsTree(httptest.NewRequest(http.MethodGet, "/", nil), url.Values{}, "gptadmin.read", nil, nil)
	if !strings.Contains(page, "Нет подходящих профилей") {
		t.Fatal("missing explanation for empty delegation options")
	}
	if strings.Contains(page, `id="rights-effect"`) {
		t.Fatal("summary remains inside the hidden manual section")
	}
}

func TestOAuthOwnerCanExplicitlyDelegateFullProfile(t *testing.T) {
	profiles := map[string]AccessProfile{"owner-superuser": {ID: "owner-superuser", Name: "Полный доступ владельца", Version: 1, AccessMode: accessModeFull, ApprovedFleet: true}}
	choices := oauthTreeDelegateChoices(profiles)
	if !strings.Contains(choices, `value="owner-superuser:1"`) {
		t.Fatal("owner profile absent from delegation choices")
	}
	grant := oauthTreeDelegation(profiles, "owner-superuser:1")
	if grant == nil || grant.ProfileID != "owner-superuser" || grant.ProfileVersion != 1 {
		t.Fatal("explicit owner delegation refused")
	}
	if oauthTreeDelegation(profiles, "owner-superuser:2") != nil {
		t.Fatal("stale delegation accepted")
	}
}

// A profile whose machines differ is described per machine: an average would
// misstate what the connection may do (servers with commands and editing, the
// Mac reading one folder). A uniform profile keeps its four short lines.
func TestOAuthProfileDescriptionIsPerMachine(t *testing.T) {
	agents := treeMachines()
	servers := oauthMachineRule{Commands: true, Files: oauthFilesEdit}
	profile, err := oauthRightsProfile(oauthRightsSpec{Name: "Дерево", Top: servers, Machines: []oauthMachineGrant{
		{Identity: oauthMachineIdentity("shell:node-44", agents), Rule: servers},
		{Identity: oauthMachineIdentity("shell:mac", agents), Rule: oauthMachineRule{Files: oauthFilesRead, Folders: []string{"/Users/user/Documents"}}},
	}}, agents)
	if err != nil {
		t.Fatal(err)
	}
	description := oauthProfileDescription(profile, agents)
	for _, wanted := range []string{
		`<tr><td>Другие подключения</td><td>не управляет</td></tr>`,
		`<tr><td>node-44</td><td>команды: запуск · файлы: читать и изменять · просмотр: только папки, разрешённые на машине</td></tr>`,
		`<tr><td>mac</td><td>команды: нет · файлы: только читать, папки: /Users/user/Documents</td></tr>`,
	} {
		if !strings.Contains(description, wanted) {
			t.Fatalf("the description lacks %s: %s", wanted, description)
		}
	}
	if strings.Contains(description, "<td>Команды</td>") || strings.Contains(description, "<td>Файлы</td>") {
		t.Fatalf("a profile of different machines was described with one average: %s", description)
	}
	roots := []string{"/srv"}
	uniform := AccessProfile{ID: "u", Version: 1, AccessMode: accessModeReadonly, AllowedTargets: []string{"hub", "shell:node-44"}, AllowedTools: []string{"file_editor"},
		ReadRoots: &roots, TargetIdentities: map[string]string{"shell:node-44": oauthMachineIdentity("shell:node-44", agents)}}
	if description := oauthProfileDescription(uniform, agents); !strings.Contains(description, "<td>Команды</td><td>не запускать</td>") ||
		!strings.Contains(description, "<td>Файлы</td><td>только читать</td>") {
		t.Fatalf("a uniform profile lost its short description: %s", description)
	}
}
