package hub

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFullProfileInspectionOwnerOptIn(t *testing.T) {
	s := New(Config{CtlToken: "fixture-owner", ConfigDir: t.TempDir()})
	t.Cleanup(func() { _ = s.Close() })
	body := `{"access_mode":"full","approval_mode":"unrestricted","allowed_targets":["*"],"allowed_tools":["*"],"inspect_all_files":true}`
	put := func(token, id, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/admin/api/access-profiles/"+id, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Match", "*")
		out := httptest.NewRecorder()
		s.requireCtl(s.adminAccessProfile)(out, req)
		return out
	}
	if got := put("fixture-owner", "inspect", body); got.Code != 200 || !strings.Contains(got.Body.String(), `"inspect_all_files":true`) {
		t.Fatalf("owner did not save opt-in: %d %s", got.Code, got.Body)
	}
	for i, invalid := range []string{
		strings.Replace(body, `"full"`, `"readonly"`, 1),
		strings.Replace(body, `"unrestricted"`, `"read_only"`, 1),
		strings.Replace(body, `"inspect_all_files":true`, `"inspect_all_files":true,"write_roots":[]`, 1),
	} {
		if got := put("fixture-owner", "invalid"+string(rune('a'+i)), invalid); got.Code != 400 {
			t.Fatalf("invalid profile accepted: %d", got.Code)
		}
	}
	profiles, err := s.accessProfilesSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	profile := profiles["inspect"]
	claims := map[string]any{"client_id": "fixture", "sub": "admin", "scope": "gptadmin.exec", "exp": time.Now().Add(time.Hour).Unix()}
	req := requestWithAccessProfile(requestWithAuthClaims(httptest.NewRequest("POST", "/mcp", nil), claims), profile)
	args := map[string]any{"action": "read_file", "path": "/outside/fixture"}
	policy, err := filesystemACLForToolRequest(req, "file:fixture", "system_inspect", args)
	if err != nil || policy == nil || policy.ReadRoots == nil || len(*policy.ReadRoots) != 1 || (*policy.ReadRoots)[0] != "/" || policy.WriteRoots != nil || profile.ReadRoots != nil || profile.WriteRoots != nil {
		t.Fatalf("inspection did not get a transient read-only ACL: %+v, %v", policy, err)
	}
	for _, tool := range []string{"shell_exec", "file_editor", "access_clients"} {
		if policy, err := filesystemACLForToolRequest(req, "shell:fixture", tool, args); policy != nil || err != nil {
			t.Fatalf("inspection flag affected %s: %+v %v", tool, policy, err)
		}
	}
	owner := taskCallerFromRequest(req)
	owner.FullInspection = true
	claims["scope"] = "gptadmin.read"
	if policy, err := filesystemACLForToolRequest(req, "file:fixture", "system_inspect", args); policy != nil || err != nil {
		t.Fatalf("readonly client inherited opt-in: %+v %v", policy, err)
	}
	if err := s.authorizeTaskReceipt(req, owner, nil); err == nil {
		t.Fatal("readonly access for the same OAuth client inherited a persisted full inspection receipt")
	}
}

func TestFullProfileInspectionRevalidatesQueuedGrant(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Server, *shellJob)
	}{
		{"valid", nil},
		{"edited arguments", func(_ *Server, j *shellJob) { j.FilesystemACL.ArgumentsSHA256 = "other" }},
		{"downgraded envelope", func(_ *Server, j *shellJob) { j.FilesystemACL.Version = 1 }},
		{"injected roots", func(_ *Server, j *shellJob) { j.FilesystemACL.WriteRoots = &[]string{"/"} }},
		{"different tool", func(_ *Server, j *shellJob) { j.ToolName = "file_editor"; j.FilesystemACL.Tool = j.ToolName }},
		{"expired OAuth", func(_ *Server, j *shellJob) { j.FilesystemACL.CredentialExpiry = time.Now().Add(-time.Minute).Unix() }},
		{"unbound OAuth", func(s *Server, _ *shellJob) { delete(s.oauthClients, "client") }},
		{"valid managed", func(s *Server, j *shellJob) {
			j.Caller.TokenID = "managed"
			j.FilesystemACL.CredentialExpiry = 0
			s.managedMCP["managed"] = managedMCPToken{ClientID: "client", ProfileID: "full", AccessMode: accessModeFull}
		}},
		{"revoked managed", func(s *Server, j *shellJob) {
			j.Caller.TokenID = "managed"
			s.managedMCP["managed"] = managedMCPToken{ClientID: "client", ProfileID: "full", AccessMode: accessModeFull, RevokedAt: 1}
		}},
		{"opted out", func(s *Server, _ *shellJob) {
			profile := s.accessProfiles["full"]
			profile.InspectAllFiles = false
			s.accessProfiles["full"] = profile
		}},
		{"replacement key", func(s *Server, _ *shellJob) { s.agents["shell:fixture"].Meta["fingerprint"] = "different" }},
		{"pending", func(s *Server, _ *shellJob) { s.agents["shell:fixture"].Status = "awaiting_approval" }},
		{"unapproved", func(s *Server, _ *shellJob) { s.agents["shell:fixture"].Meta["approved"] = false }},
		{"old executor", func(s *Server, _ *shellJob) { s.agents["shell:fixture"].Meta["filesystem_acl_version"] = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := AccessProfile{ID: "full", Version: 1, AccessMode: accessModeFull, InspectAllFiles: true}
			s := &Server{
				accessProfiles: map[string]AccessProfile{"full": profile},
				oauthClients:   map[string]oauthClientMetadata{"client": {ProfileID: "full"}},
				managedMCP:     map[string]managedMCPToken{},
				agents: map[string]*Agent{"shell:fixture": {Status: "online", Meta: map[string]any{
					"approved": true, "filesystem_acl_version": 2, "server_id": "executor", "fingerprint": "pinned-key",
				}}},
			}
			r := requestWithAccessProfile(requestWithAuthClaims(httptest.NewRequest("POST", "/mcp", nil), map[string]any{
				"client_id": "client", "scope": "gptadmin.exec", "exp": time.Now().Add(time.Hour).Unix(),
			}), profile)
			args := map[string]any{"action": "read_file", "path": "/outside.txt"}
			policy, err := filesystemACLForToolRequest(r, "file:fixture", "system_inspect", args)
			if err != nil || policy == nil {
				t.Fatalf("no inspection policy: %v", err)
			}
			policy.ExecutorIdentity = s.inspectionExecutorIdentityLocked("fixture", policy.Target)
			policy.JobID = "job"
			job := &shellJob{ID: "job", Server: "fixture", ToolName: "system_inspect", FilesystemACL: policy, Caller: taskCallerFromRequest(r)}
			digest := policy.ArgumentsSHA256
			if tc.change != nil {
				tc.change(s, job)
			}
			valid := tc.name == "valid" || tc.name == "valid managed"
			if err := s.validateFilesystemACLJobLocked(job, digest); (err == nil) != valid {
				t.Fatalf("valid=%v, got %v", valid, err)
			}
		})
	}
}

func TestFilesystemProfilePreservesAbsentAndExplicitEmptyRoots(t *testing.T) {
	legacy, err := normalizeAccessProfile(AccessProfile{ID: "legacy", AccessMode: accessModeFull, Version: 1})
	if err != nil || filesystemACLActive(legacy) {
		t.Fatalf("absent roots must keep legacy behavior: active=%v err=%v", filesystemACLActive(legacy), err)
	}
	empty := []string{}
	active, err := normalizeAccessProfile(AccessProfile{ID: "active", AccessMode: accessModeFull, Version: 1, ReadRoots: &empty})
	if err != nil || !filesystemACLActive(active) || active.ReadRoots == nil || len(*active.ReadRoots) != 0 || active.WriteRoots != nil {
		t.Fatalf("explicit empty root list was not preserved: %#v err=%v", active, err)
	}
	cloned := cloneAccessProfile(active)
	if cloned.ReadRoots == active.ReadRoots || cloned.ReadRoots == nil || len(*cloned.ReadRoots) != 0 {
		t.Fatal("cloned roots must retain explicit empty and not share the pointer")
	}
	statePath := filepath.Join(t.TempDir(), "profiles.json")
	if err := saveAccessProfilesState(statePath, map[string]AccessProfile{"legacy": legacy, "active": active}); err != nil {
		t.Fatal(err)
	}
	loaded, err := readAccessProfilesState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded["legacy"].ReadRoots != nil || loaded["legacy"].WriteRoots != nil {
		t.Fatal("legacy absent roots changed during persistence")
	}
	if loaded["active"].ReadRoots == nil || len(*loaded["active"].ReadRoots) != 0 {
		t.Fatal("explicit empty roots changed during persistence")
	}
}

func TestFilesystemProfileAuthorizationFailsClosedAndKeepsSafeFacade(t *testing.T) {
	read := []string{"/tmp/allowed"}
	profile := AccessProfile{ID: "scoped", AccessMode: accessModeFull, ReadRoots: &read}
	r := requestWithAccessProfile(httptest.NewRequest("POST", "/mcp", nil), profile)
	cases := []struct {
		target string
		tool   string
		args   map[string]any
		allow  bool
	}{
		{"hub", "ro", nil, true},
		{"file:host", "system_inspect", map[string]any{"action": "read_file", "path": "/tmp/allowed/a"}, true},
		{"shell:host", "shell_exec", map[string]any{"cmd": "cat /tmp/allowed/a"}, false},
		{"file:host", "file_editor", map[string]any{"action": "view"}, true},
		{"file:host", "file_editor", map[string]any{"action": "create"}, false},
		{"file:host", "file_checkpoint", map[string]any{"action": "restore"}, false},
		{"file:host", "file_backup", map[string]any{"action": "restore"}, false},
		{"child", "mcp_call", map[string]any{"name": "read"}, false},
		{"mcp:shell:host:GrepMesh", "search", map[string]any{"query": "safe"}, true},
		{"mcp:shell:host:GrepMesh", "read_text", map[string]any{"path": "/tmp/allowed/a"}, true},
		{"mcp:shell:host:OtherMCP", "search", map[string]any{"query": "safe"}, false},
		{"mcp:shell:host:GrepMesh", "find_duplicates", map[string]any{"roots": []any{"/tmp/allowed"}}, false},
		{"child", "resources/read", map[string]any{"uri": "file:///tmp/allowed/a"}, false},
		{"shell:host", "system_resource_summary", map[string]any{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.target+"/"+tc.tool, func(t *testing.T) {
			err := authorizeFilesystemProfileAction(r, tc.target, tc.tool, tc.args)
			if (err == nil) != tc.allow {
				t.Fatalf("allow=%v err=%v", tc.allow, err)
			}
		})
	}
}

func TestGrepMeshReadCallCarriesTheExistingFilesystemACLQueueBinding(t *testing.T) {
	read := []string{"/srv/docs"}
	profile := AccessProfile{ID: "grepmesh-reader", AccessMode: accessModeReadonly, Version: 7, ReadRoots: &read}
	request := requestWithAccessProfile(httptest.NewRequest("POST", "/mcp", nil), profile)
	args := map[string]any{
		"ref": "GrepMesh", "name": "search",
		"arguments": map[string]any{"query": "fixture marker", "roots": []any{"docs"}},
	}
	policy, err := filesystemACLForRequest(request, "shell:node-100", "mcp_call", args)
	if err != nil || policy == nil {
		t.Fatalf("filesystem ACL policy=%#v err=%v", policy, err)
	}
	if policy.ProfileID != profile.ID || policy.ProfileVersion != profile.Version ||
		policy.Tool != "mcp_call" || policy.ReadRoots == nil || len(*policy.ReadRoots) != 1 || (*policy.ReadRoots)[0] != read[0] {
		t.Fatalf("existing queue ACL was not bound to the caller profile: %#v", policy)
	}
	for _, bad := range []map[string]any{
		{"ref": "OtherMCP", "name": "search"},
		{"ref": "GrepMesh", "name": "find_duplicates"},
	} {
		if _, err := filesystemACLForRequest(request, "shell:node-100", "mcp_call", bad); err == nil {
			t.Fatalf("filesystem-bound child call was not denied: %#v", bad)
		}
	}
}

func TestFilesystemProfileWriteOnlyDoesNotGrantRead(t *testing.T) {
	writes := []string{"/tmp/writable"}
	r := requestWithAccessProfile(httptest.NewRequest("POST", "/mcp", nil), AccessProfile{ID: "write-only", AccessMode: accessModeFull, WriteRoots: &writes})
	if err := authorizeFilesystemProfileAction(r, "file:host", "file_editor", map[string]any{"action": "view"}); err == nil {
		t.Fatal("write_roots alone must not grant file reads")
	}
	if err := authorizeFilesystemProfileAction(r, "file:host", "file_editor", map[string]any{"action": "create"}); err != nil {
		t.Fatalf("write_roots should allow blind create to reach path check: %v", err)
	}
	if err := authorizeFilesystemProfileAction(r, "file:host", "file_editor", map[string]any{"action": "str_replace"}); err == nil {
		t.Fatal("read-dependent write was allowed without read_roots")
	}
}

func TestFilesystemACLQueueBindingRejectsChangedArgsAndProfile(t *testing.T) {
	read := []string{"/srv/project"}
	write := []string{"/srv/project/out"}
	profile := AccessProfile{ID: "scoped", Version: 4, ReadRoots: &read, WriteRoots: &write}
	args := map[string]any{"action": "create", "path": "/srv/project/out/result.txt", "content": "safe"}
	r := requestWithAccessProfile(httptest.NewRequest("POST", "/mcp", nil), profile)
	policy, err := filesystemACLForRequest(r, "file:node-a", "file_editor", args)
	if err != nil || policy == nil {
		t.Fatalf("policy=%#v err=%v", policy, err)
	}
	policy.JobID = "job-1"
	job := &shellJob{ID: "job-1", Server: "node-a", ToolName: "file_editor", FilesystemACL: policy}
	s := &Server{accessProfiles: map[string]AccessProfile{"scoped": profile}}
	digest, err := filesystemACLArgumentsDigest(args)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.validateFilesystemACLJobLocked(job, digest); err != nil {
		t.Fatalf("valid binding rejected: %v", err)
	}
	if err := s.validateFilesystemACLJobLocked(job, "different"); err == nil {
		t.Fatal("changed args digest accepted")
	}
	changed := profile
	changed.Version++
	s.accessProfiles[profile.ID] = changed
	if err := s.validateFilesystemACLJobLocked(job, digest); err == nil {
		t.Fatal("queued policy survived profile version change")
	}
}

func TestFilesystemResourceSummaryIsReadOnlyForBoundAndReadonlyProfiles(t *testing.T) {
	profile := AccessProfile{ID: "metrics-reader", AccessMode: accessModeReadonly, ApprovalMode: approvalModeReadOnly,
		AllowedTargets: []string{"shell:node-a"}, AllowedTools: []string{"system_resource_summary"}}
	r := requestWithAccessProfile(httptest.NewRequest("POST", "/mcp", nil), profile)
	if err := authorizeToolAction(r, "shell:node-a", "system_resource_summary", map[string]any{}); err != nil {
		t.Fatalf("typed resource summary denied: %v", err)
	}
	if operationIsWrite("shell:node-a", "system_resource_summary", map[string]any{}) {
		t.Fatal("typed resource summary was classified as a write")
	}
}

func TestGrepMeshOwnerGrantIsBoundAndRevocable(t *testing.T) {
	t.Setenv("GPTADMIN_GREPMESH_READ_GRANT", `{"profile":"owner","target":"shell:admin-node-100","roots":["/srv/images"]}`)
	owner := AccessProfile{ID: "owner", AccessMode: accessModeFull, Version: 4}
	args := map[string]any{"ref": "admin-node-100-GrepMesh", "name": "search", "arguments": map[string]any{"query": "image"}}
	req := requestWithAccessProfile(httptest.NewRequest("POST", "/mcp", nil), owner)
	policy, err := filesystemACLForRequest(req, "shell:admin-node-100", "mcp_call", args)
	if err != nil || policy == nil || len(*policy.ReadRoots) != 1 || (*policy.ReadRoots)[0] != "/srv/images" {
		t.Fatal("missing read grant", err)
	}
	policy.JobID = "j"
	job := &shellJob{ID: "j", Server: "admin-node-100", ToolName: "mcp_call", Arguments: args, FilesystemACL: policy}
	hub := &Server{accessProfiles: map[string]AccessProfile{"owner": owner}}
	if err = hub.validateFilesystemACLJobLocked(job, policy.ArgumentsSHA256); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*http.Request{httptest.NewRequest("POST", "/mcp", nil), requestWithAccessProfile(req, AccessProfile{ID: "other", AccessMode: accessModeFull})} {
		if p, e := filesystemACLForRequest(r, "shell:admin-node-100", "mcp_call", args); e != nil || p != nil {
			t.Fatal("unexpected grant")
		}
	}
	empty := []string{}
	scoped := owner
	scoped.ReadRoots = &empty
	if _, err := filesystemACLForRequest(requestWithAccessProfile(req, scoped), "shell:admin-node-100", "mcp_call", args); err == nil {
		t.Fatal("explicit denial lost")
	}
	t.Setenv("GPTADMIN_GREPMESH_READ_GRANT", "")
	if err = hub.validateFilesystemACLJobLocked(job, policy.ArgumentsSHA256); err == nil {
		t.Fatal("revoked grant accepted")
	}
}

func TestUnboundFullClientGrepMeshRead(t *testing.T) {
	t.Setenv("GPTADMIN_GREPMESH_READ_GRANT", `{"profile":"owner","target":"shell:node","roots":["/srv/files"]}`)
	args := map[string]any{"ref": "node-GrepMesh", "name": "search", "arguments": map[string]any{"query": "aifence-js-executor"}}
	request := func(scope string) *http.Request {
		return requestWithAuthClaims(httptest.NewRequest("POST", "/mcp", nil), map[string]any{"client_id": "claude", "jti": "credential", "scope": scope})
	}
	req := request("gptadmin.exec")
	p, err := filesystemACLForRequest(req, "shell:node", "mcp_call", args)
	if err != nil || p == nil || p.ReadRoots == nil || len(*p.ReadRoots) != 1 || (*p.ReadRoots)[0] != "/srv/files" || p.WriteRoots != nil {
		t.Fatalf("missing full-client read grant: %v", err)
	}
	p.JobID = "j"
	j := &shellJob{ID: "j", Server: "node", ToolName: "mcp_call", Arguments: args, FilesystemACL: p, Caller: taskCallerFromRequest(req)}
	s := &Server{}
	if err = s.validateFilesystemACLJobLocked(j, p.ArgumentsSHA256); err != nil {
		t.Fatal(err)
	}
	if err = s.authorizeTaskReceipt(req, j.Caller, p); err != nil {
		t.Fatal(err)
	}
	if err = s.authorizeTaskReceipt(request("gptadmin.read"), j.Caller, p); err == nil {
		t.Fatal("readonly receipt after downgrade")
	}
	for _, r := range []*http.Request{request("gptadmin.read"), httptest.NewRequest("POST", "/mcp", nil)} {
		if policy, e := filesystemACLForRequest(r, "shell:node", "mcp_call", args); e != nil || policy != nil {
			t.Fatal("unexpected read grant")
		}
	}
	roots := []string{"/srv/narrow"}
	scoped := requestWithAccessProfile(request("gptadmin.read"), AccessProfile{ID: "reader", AccessMode: accessModeReadonly, ReadRoots: &roots, Version: 2})
	if q, e := filesystemACLForRequest(scoped, "shell:node", "mcp_call", args); e != nil || q == nil || (*q.ReadRoots)[0] != "/srv/narrow" {
		t.Fatal("lost profile roots")
	}
	s.managedMCP = map[string]managedMCPToken{"credential": {RevokedAt: 1}}
	if err = s.validateFilesystemACLJobLocked(j, p.ArgumentsSHA256); err == nil {
		t.Fatal("revoked credential retained access")
	}
	delete(s.managedMCP, "credential")
	p.CredentialExpiry = 1
	if err = s.validateFilesystemACLJobLocked(j, p.ArgumentsSHA256); err == nil {
		t.Fatal("expired credential retained access")
	}
	p.CredentialExpiry = 0
	j.Caller.ClientID = "other"
	if err = s.validateFilesystemACLJobLocked(j, p.ArgumentsSHA256); err == nil {
		t.Fatal("grant accepted a different caller")
	}
	j.Caller.ClientID = "claude"
	s.oauthClients = map[string]oauthClientMetadata{"claude": {ProfileID: "reader"}}
	if err = s.validateFilesystemACLJobLocked(j, p.ArgumentsSHA256); err == nil {
		t.Fatal("grant survived client rebind")
	}
}
