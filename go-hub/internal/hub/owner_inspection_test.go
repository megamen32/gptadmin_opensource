package hub

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOwnerInspectionWithoutOptIn(t *testing.T) {
	s := &Server{oauthClients: map[string]oauthClientMetadata{"app": {Role: "owner"}}, agents: map[string]*Agent{"shell:fixture": {Status: "online", Meta: map[string]any{"approved": true, "filesystem_acl_version": 2, "server_id": "executor", "fingerprint": "pinned-key"}}}}
	claims := map[string]any{"client_id": "app", "scope": "gptadmin.exec", "exp": time.Now().Add(time.Hour).Unix()}
	r := requestWithAuthClaims(httptest.NewRequest("POST", "/mcp", nil), claims)
	args := map[string]any{"action": "read_file", "path": "/outside/report.json"}
	p, err := s.toolFilesystemACL(r, "shell:fixture", "system_inspect", args)
	if err != nil || p == nil || p.Version != 2 || p.ReadRoots == nil || strings.Join(*p.ReadRoots, ",") != "/" || p.WriteRoots != nil {
		t.Fatalf("owner fell back to executor folders: %+v %v", p, err)
	}
	p.JobID = "job"
	p.ExecutorIdentity = s.inspectionExecutorIdentityLocked("fixture", p.Target)
	j := &shellJob{ID: p.JobID, Server: "fixture", ToolName: p.Tool, Caller: taskCallerFromRequest(r), FilesystemACL: p}
	if err := s.validateFilesystemACLJobLocked(j, p.ArgumentsSHA256); err != nil {
		t.Fatal(err)
	}
	s.oauthClients["app"] = oauthClientMetadata{Role: "admin"}
	if s.validateFilesystemACLJobLocked(j, p.ArgumentsSHA256) == nil {
		t.Fatal("demoted owner kept queued access")
	}
	if p, err := s.toolFilesystemACL(r, "shell:fixture", "system_inspect", args); err != nil || p != nil {
		t.Fatal("admin inherited owner access")
	}
	s.oauthClients["app"] = oauthClientMetadata{Role: "owner", ProfileID: "limited"}
	limited := requestWithAccessProfile(r, AccessProfile{ID: "limited", Version: 1, AccessMode: accessModeFull, ReadRoots: &[]string{"/reports"}})
	if p, err := s.toolFilesystemACL(limited, "shell:fixture", "system_inspect", args); err != nil || p == nil || strings.Join(*p.ReadRoots, ",") != "/reports" {
		t.Fatal("owner escaped explicit roots")
	}
}

func TestOAuthInspectionStatus(t *testing.T) {
	agents := treeMachines()
	if got := oauthCurrentRights(oauthClientMetadata{Role: "owner"}, nil, agents); !strings.Contains(got, "Просмотр недоступен") || !strings.Contains(got, "node-44") {
		t.Fatal(got)
	}
	p := AccessProfile{ID: "reports", Name: "Reports", AllowedTools: []string{"system_inspect"}, ReadRoots: &[]string{"/reports/<daily>"}, WriteRoots: &[]string{}}
	for _, got := range []string{oauthProfileDescription(p, nil), oauthCurrentRights(oauthClientMetadata{ProfileID: p.ID}, map[string]AccessProfile{p.ID: p}, nil)} {
		if !strings.Contains(got, "/reports/&lt;daily&gt;") || !strings.Contains(got, "запись запрещена") || strings.Contains(got, "все файлы") {
			t.Fatal(got)
		}
	}
	for role, want := range map[string]string{"owner": "без ограничения папок", "admin": "только папки, разрешённые на машине"} {
		if got := oauthCurrentRights(oauthClientMetadata{Role: role}, nil, nil); !strings.Contains(got, want) {
			t.Errorf("%s: %s", role, got)
		}
	}
}
