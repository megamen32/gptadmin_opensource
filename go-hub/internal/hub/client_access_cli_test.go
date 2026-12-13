package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLocalOwnerCLIRealAccess(t *testing.T) {
	s := authContinuityNode(t, "writer", "")
	_, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profiles["owner-superuser"] = AccessProfile{ID: "owner-superuser", Name: "Owner", AccessMode: "full", ApprovalMode: "bounded_autonomous", AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}, Version: 1}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	token, one, err := s.issueManagedMCPToken("fixture", 1, s.cfg.PublicOrigin, s.cfg.MCPResource)
	if err != nil {
		t.Fatal(err)
	}
	_, sibling, err := s.issueManagedMCPToken("fixture", 1, s.cfg.PublicOrigin, s.cfg.MCPResource)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	u, _ := url.Parse(ts.URL)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "node"), 0700); err != nil {
		t.Fatal(err)
	}
	env := filepath.Join(root, "node", "gptadmin.env")
	write := func(credential string) {
		if err := os.WriteFile(env, []byte("GPTADMIN_HUB_PORT="+u.Port()+"\nCTL_TOKEN="+credential+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("fixture-owner")
	program := `import sys,json
from pathlib import Path
from scripts import gptadmin_node_manage as n
from types import SimpleNamespace
n.require_root=lambda:None
a=SimpleNamespace(name='node',connection=sys.argv[2],action=sys.argv[3],profile='owner-superuser',level='owner',request_key=sys.argv[4],yes=True,operation=sys.argv[5] or None)
n.cmd_client_access(a,n.Layout(config_root=Path(sys.argv[1])),None)`
	run := func(action, key, op string, ok bool) map[string]any {
		t.Helper()
		c := exec.Command("python3", "-c", program, root, one.ID, action, key, op)
		c.Dir = "../../.."
		out, e := c.CombinedOutput()
		if (e == nil) != ok {
			t.Fatalf("CLI %s: %v %s", action, e, out)
		}
		if !ok {
			return nil
		}
		var result map[string]any
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatal(err, string(out))
		}
		return result
	}
	r := run("assign", "fixture-grant", "", true)
	recovered := run("show", "fixture-grant", "", true)
	if recovered["operation_id"] != r["operation_id"] {
		t.Fatal("receipt recovery failed")
	}
	if s.managedMCP[one.ID].Role != "owner" || s.managedMCP[sibling.ID].Role != "client" {
		t.Fatal("incorrect assignment or sibling changed")
	}
	res := authContinuityHTTP(s, http.MethodGet, "/admin/api/client-access/"+url.PathEscape(one.ID), token, nil)
	if res.Code != http.StatusOK {
		t.Fatalf("new owner effective access %d", res.Code)
	}
	run("undo", "fixture-undo", fmt.Sprint(r["operation_id"]), true)
	if s.managedMCP[one.ID].Role != "client" || s.managedMCP[sibling.ID].Role != "client" {
		t.Fatal("undo or sibling incorrect")
	}
	write(token)
	run("assign", "ordinary-denied", "", false)
	if s.managedMCP[one.ID].Role != "client" {
		t.Fatal("ordinary credential changed access")
	}
}
