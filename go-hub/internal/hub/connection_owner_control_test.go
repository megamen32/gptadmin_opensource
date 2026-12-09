package hub

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestConnectionOwnerControlFacadeCannotBypassPrivateRef(t *testing.T) {
	s := &Server{agents: map[string]*Agent{"shell:test": {AgentID: "shell:test", Meta: map[string]any{"mcp_agents": []any{
		map[string]any{"ref": "private", "enabled": true, "owner_profile_id": "zcode-owner"},
	}}}}}
	for _, target := range []string{"shell:test", "control:test"} {
		for _, identity := range []struct{ client, profile string }{{"foreign", "other-owner"}, {"unbound", ""}, {"same-unscoped", "zcode-owner"}} {
			t.Run(target+"/"+identity.client, func(t *testing.T) {
				req := connectionTestRequest(identity.client, identity.profile, 1)
				cases := []struct {
					tool string
					args map[string]any
				}{
					{"mcp_tools", map[string]any{"ref": "private"}},
					{"mcp_call", map[string]any{"ref": "private"}},
					{"mcp_request", map[string]any{"ref": "private"}},
					{"mcp_connection_close", map[string]any{"ref": "private"}},
					{"mcp_manage", map[string]any{"action": "status", "ref": "private"}},
					{"mcp_manage", map[string]any{"action": "upsert", "config": map[string]any{"ref": "private"}}},
					{"mcp_manage", map[string]any{"action": "upsert", "ref": "private", "config": map[string]any{"url": "https://fixture.invalid/mcp"}}},
					{"mcp_manage", map[string]any{"action": "upsert", "config": map[string]any{"ref": " private "}}},
					{"mcp_manage", map[string]any{"action": "upsert", "ref": "private", "config": map[string]any{"ref": " "}}},
					{"mcp_manage", map[string]any{"action": "upsert", "ref": " private ", "config": map[string]any{"url": "https://fixture.invalid/mcp"}}},
				}
				for _, tc := range cases {
					if err := s.authorizeMCPConnectionOwner(req, target, tc.tool, tc.args); err == nil {
						t.Fatalf("private child accepted through %s", tc.tool)
					}
					response, status := s.executeMCPTool(req, target, tc.tool, tc.args, false, time.Second, "")
					if status != http.StatusForbidden || firstString(response, "job_id") != "" {
						t.Fatalf("private child passed full dispatch through %s: status=%d", tc.tool, status)
					}
				}
			})
		}
	}
	matching := connectionTestRequest("same", "zcode-owner", 1)
	matching = matching.WithContext(context.WithValue(matching.Context(), connectionContextKey{}, connectionScope{
		Target: "mcp:shell:test:private", Key: "trusted", Instance: "generation",
	}))
	for _, target := range []string{"shell:test", "control:test"} {
		if err := s.authorizeMCPConnectionOwner(matching, target, "mcp_tools", map[string]any{"ref": "private"}); err != nil {
			t.Fatalf("managed owner connection refused through %s: %v", target, err)
		}
	}
}
