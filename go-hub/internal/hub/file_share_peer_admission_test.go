package hub

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFileSharePeerRebuiltRequestUsesValidProtocol(t *testing.T) {
	peer := peerTestHub(t, "fixture-token", nil)
	headers := make(chan http.Header, 1)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		var raw bytes.Buffer
		if err := json.NewDecoder(io.TeeReader(r.Body, &raw)).Decode(&body); err != nil {
			t.Error(err)
		}
		meta := mapValue(mapValue(body["params"])["_meta"])
		if meta["io.modelcontextprotocol/protocolVersion"] != mcpProtocolVersion || meta["io.modelcontextprotocol/clientCapabilities"] == nil || meta["io.modelcontextprotocol/clientInfo"] == nil {
			t.Error("missing peer metadata")
		}
		r.Body = io.NopCloser(&raw)
		headers <- r.Header.Clone()
		peer.Handler().ServeHTTP(w, r)
	}))
	defer web.Close()
	owner := peerTestHub(t, "fixture-token", map[string]string{"shell:peer": web.URL})
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer fixture-token")
	req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", "exec")
	result, status := owner.forwardFilePeerCall(req, "shell:peer", fileShareToolName, map[string]any{"action": "list"})
	if status != http.StatusOK || firstString(result, "status") == "failed" {
		t.Fatalf("peer file list failed: status=%d result=%v", status, result)
	}
	got := <-headers
	if got.Get("MCP-Protocol-Version") != mcpProtocolVersion || got.Get("Mcp-Method") != "tools/call" || got.Get("Mcp-Name") != fileShareToolName || got.Get("Authorization") != "Bearer fixture-token" {
		t.Fatal("rebuilt peer request lost its route or caller")
	}
	if req.Header.Get("MCP-Protocol-Version") != mcpProtocolVersion || req.Header.Get("Mcp-Name") != "exec" {
		t.Fatal("peer forwarding modified the original request")
	}
}

func TestFileSharePeerRetainsLegacyWireAndOriginalHeaders(t *testing.T) {
	peer := peerTestHub(t, "fixture-token", nil)
	web := httptest.NewServer(peer.Handler())
	defer web.Close()
	owner := peerTestHub(t, "fixture-token", map[string]string{"shell:peer": web.URL})
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer fixture-token")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	req.Header.Set("Mcp-Name", "original")
	result, status := owner.forwardFilePeerCall(req, "shell:peer", fileShareToolName, map[string]any{"action": "list"})
	if status != http.StatusOK || firstString(result, "status") == "failed" || req.Header.Get("Mcp-Name") != "original" {
		t.Fatalf("legacy forwarding: %d %v", status, result)
	}
}
