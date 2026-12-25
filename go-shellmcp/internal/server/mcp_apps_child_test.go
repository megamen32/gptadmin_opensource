package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// An MCP Apps child keeps its ui:// view and the view's _meta when the Hub
// reads it unscoped through mcp_request, and it is told the end client may
// render MCP Apps.
func TestChildMCPAppsResourceReadUnscoped(t *testing.T) {
	const uri = "ui://dom-mirror/browser-v1.html"
	var advertised map[string]any
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		id := req["id"]
		params, _ := req["params"].(map[string]any)
		reply := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		}
		switch req["method"] {
		case "server/discover":
			w.WriteHeader(http.StatusBadRequest)
		case "initialize":
			advertised, _ = params["capabilities"].(map[string]any)
			reply(map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"resources": map[string]any{}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "resources/read":
			if params["uri"] != uri {
				t.Errorf("uri changed: %v", params["uri"])
			}
			reply(map[string]any{"contents": []any{map[string]any{"uri": uri, "mimeType": "text/html;profile=mcp-app", "text": "<!doctype html><p>view</p>",
				"_meta": map[string]any{"ui": map[string]any{"prefersBorder": true}}}}})
		default:
			t.Errorf("unexpected child method %v", req["method"])
		}
	}))
	defer child.Close()

	s := New(Config{MCPConfig: filepath.Join(t.TempDir(), "mcp.json"), SpillDir: t.TempDir()})
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": map[string]any{"ref": "child", "transport": "streamable-http", "url": child.URL, "enabled": true}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.callMCPTool(context.Background(), "mcp_request", map[string]any{"ref": "child", "method": "resources/read", "params": map[string]any{"uri": uri}})
	if err != nil {
		t.Fatalf("unscoped mcp_request: %v", err)
	}
	structured, _ := got["structuredContent"].(map[string]any)
	result, _ := structured["result"].(map[string]any)
	contents, _ := result["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("contents lost: %#v", got)
	}
	item, _ := contents[0].(map[string]any)
	ui, _ := item["_meta"].(map[string]any)["ui"].(map[string]any)
	if item["mimeType"] != "text/html;profile=mcp-app" || ui["prefersBorder"] != true {
		t.Fatalf("view or its _meta changed: %#v", item)
	}
	extensions, _ := advertised["extensions"].(map[string]any)
	if _, ok := extensions["io.modelcontextprotocol/ui"]; !ok {
		t.Fatalf("child was not offered MCP Apps: %#v", advertised)
	}
	if _, err := s.callMCPTool(context.Background(), "mcp_request", map[string]any{"ref": "child", "method": "tools/call"}); err == nil {
		t.Fatal("mcp_request must still refuse tool calls")
	}
}
