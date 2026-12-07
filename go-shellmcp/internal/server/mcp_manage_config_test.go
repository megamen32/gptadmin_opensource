package server

import (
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
