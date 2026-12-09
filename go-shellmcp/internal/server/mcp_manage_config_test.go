package server

import (
	"path/filepath"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestNormalizeTransport(t *testing.T) {
	cases := []struct{ in, cmd, url, want string }{
		{"", "", "https://x/mcp", "streamable-http"},
		{"", "npx", "", "stdio"},
		{"streamable_http", "", "https://x", "streamable-http"},
		{"http", "", "https://x", "streamable-http"},
		{"SSE", "", "https://x", "sse"},
	}
	for _, c := range cases {
		if got := normalizeTransport(c.in, c.cmd, c.url); got != c.want {
			t.Fatalf("%+v -> %q", c, got)
		}
	}
}

func TestNormalizeUpsertAgentFillsRefNameAndOAuth(t *testing.T) {
	raw := upsertConfigForDecode(map[string]any{"url": "https://x/mcp", "oauth": true})
	if o, ok := raw["oauth"].(map[string]any); !ok || o["enabled"] != true {
		t.Fatalf("oauth shorthand not expanded: %v", raw)
	}
	agent := normalizeUpsertAgent(supervisor.Agent{URL: "https://x/mcp"}, "lin", map[string]any{"url": "https://x/mcp"})
	if agent.Ref != "lin" || agent.Name != "lin" || agent.Transport != "streamable-http" {
		t.Fatalf("got %+v", agent)
	}
}

func TestMCPManagePaddedConfigRefUsesCanonicalChild(t *testing.T) {
	s := New(Config{MCPConfig: filepath.Join(t.TempDir(), "children.json"), SpillDir: t.TempDir()})
	defer s.Close()
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": map[string]any{
		"ref": "child", "url": "https://example.test/before",
	}}); err != nil {
		t.Fatal(err)
	}
	generation := s.childMCP.Generation("child")
	padded := " \tchild \n"
	result, err := s.mcpManage(map[string]any{
		"action": "upsert", "ref": "fallback",
		"config": map[string]any{"ref": padded, "url": "https://example.test/after"},
	})
	if err != nil {
		t.Fatal(err)
	}
	saved := result["structuredContent"].(map[string]any)
	if saved["ref"] != "child" || saved["next_action"].(map[string]any)["ref"] != "child" {
		t.Errorf("upsert did not report the canonical configured ref: %#v", saved)
	}
	if s.childMCP.Generation("child") <= generation || s.childMCP.Generation(padded) != 0 {
		t.Errorf("upsert invalidated a different child key: before=%d canonical=%d padded=%d", generation, s.childMCP.Generation("child"), s.childMCP.Generation(padded))
	}
	agent, err := s.supervisor.Agent("child")
	if err != nil || agent.Name != "child" || agent.URL != "https://example.test/after" {
		t.Errorf("canonical definition was not updated: agent=%#v err=%v", agent, err)
	}
	if _, err := s.supervisor.Agent("fallback"); err != supervisor.ErrUnknownRef {
		t.Errorf("nonblank config.ref did not retain precedence: %v", err)
	}
}
