package hub

import (
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLocalInstructionCLIRealMCP(t *testing.T) {
	s, _ := instructionSetServer(t)
	defer s.Close()
	if err := s.updateInstructionSets(func(sets map[string]InstructionSet) error {
		for _, id := range []string{"personal", "sibling"} {
			sets[id] = InstructionSet{ID: id, Content: "original", Version: instructionSetVersion("original")}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	u, _ := url.Parse(ts.URL)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "node"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "node", "gptadmin.env"), []byte("GPTADMIN_HUB_PORT="+u.Port()+"\nCTL_TOKEN=ctl\n"), 0600); err != nil {
		t.Fatal(err)
	}
	program := `import sys
from pathlib import Path
from types import SimpleNamespace
from scripts import gptadmin_node_manage as n
n.require_root=lambda:None
n.cmd_instruction_set(SimpleNamespace(name='node',action='append',set_id='personal',text='reminder',yes=True), n.Layout(config_root=Path(sys.argv[1])), None)`
	c := exec.Command("python3", "-c", program, root)
	c.Dir = "../../.."
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("CLI: %s %v", out, err)
	}
	got, status := accessToolTest(t, s, "ctl", "instruction_sets", map[string]any{"action": "get", "id": "personal"})
	if status != 200 || got["content"] != "original\n\nreminder" {
		t.Fatalf("readback: %v", got)
	}
	sibling, _ := accessToolTest(t, s, "ctl", "instruction_sets", map[string]any{"action": "get", "id": "sibling"})
	if sibling["content"] != "original" {
		t.Fatalf("sibling changed: %v", sibling)
	}
	ordinary, _, err := s.issueManagedMCPToken("ordinary", 1, s.cfg.PublicOrigin, s.cfg.MCPResource)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "node", "gptadmin.env"), []byte("GPTADMIN_HUB_PORT="+u.Port()+"\nCTL_TOKEN="+ordinary+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c = exec.Command("python3", "-c", program, root)
	c.Dir = "../../.."
	if out, err := c.CombinedOutput(); err == nil {
		t.Fatalf("ordinary credential accepted: %s", out)
	}
	got, _ = accessToolTest(t, s, "ctl", "instruction_sets", map[string]any{"action": "get", "id": "personal"})
	if got["content"] != "original\n\nreminder" {
		t.Fatalf("denial changed content: %v", got)
	}
}
