package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestChildResourceTemplatesPreservesCursor(t *testing.T) {
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{"protocolVersion": "2025-03-26"}
		if req.Method == "resources/templates/list" {
			if req.Params["cursor"] != "next-page" {
				t.Errorf("cursor lost: %v", req.Params)
			}
			result = map[string]any{"resourceTemplates": []any{map[string]any{"uriTemplate": "fixture://{name}", "name": "fixture"}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer child.Close()
	s := New(Config{MCPConfig: filepath.Join(t.TempDir(), "mcp.json"), SpillDir: t.TempDir()})
	defer s.Close()
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": map[string]any{"ref": "child", "transport": "streamable-http", "url": child.URL, "enabled": true}}); err != nil {
		t.Fatal(err)
	}
	_, err := s.mcpChildRequest(context.Background(), map[string]any{"ref": "child", "method": "resources/templates/list", "params": map[string]any{"cursor": "next-page"}})
	if err != nil {
		t.Fatal(err)
	}
}
