package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestChildMCPHealthAuthorizationRequired(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		want string
	}{
		{"unauthorized", http.StatusUnauthorized, "auth_required"},
		{"unavailable", http.StatusServiceUnavailable, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("WWW-Authenticate", "Bearer resource_metadata=\"https://example.invalid/metadata\"")
				http.Error(w, "secret upstream response", tc.code)
			}))
			defer upstream.Close()
			s := New(Config{MCPConfig: filepath.Join(t.TempDir(), "mcp.json"), SpillDir: t.TempDir()})
			defer s.Close()
			if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": map[string]any{"ref": "remote", "transport": "streamable-http", "url": upstream.URL, "enabled": true}}); err != nil {
				t.Fatal(err)
			}
			s.refreshMCPHealth(context.Background())
			agents := s.mcpAgentsForCapabilities()
			if len(agents) != 1 {
				t.Fatalf("agents=%#v", agents)
			}
			health := agents[0]["health"].(map[string]any)
			protocol := health["protocol"].(map[string]any)
			if protocol["state"] != tc.want {
				t.Fatalf("protocol=%#v", protocol)
			}
			if tc.code == 401 && protocol["last_error"] != "MCP authorization required (HTTP 401)" {
				t.Fatalf("protocol=%#v", protocol)
			}
		})
	}
}
