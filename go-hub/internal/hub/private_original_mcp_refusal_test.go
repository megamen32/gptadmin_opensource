package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNativeMCPCannotFallbackForUnimplementedSealedOriginal(t *testing.T) {
	s, target, _, token := directDrainFixture(t, false)
	for _, shape := range []any{nil, map[string]any{"request_id": "71000000000000000000000000000000", "original_b64": "e30="}} {
		input := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "shell_exec", "arguments": map[string]any{},
				"_meta": map[string]any{"com.gptadmin/sealedLocalOriginalV1": shape}}}
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/server/"+exposedAgentSlug(target)+"/mcp", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		r.Header.Set("MCP-Protocol-Version", "2026-07-28")
		r.Header.Set("Mcp-Method", "tools/call")
		r.Header.Set("Mcp-Name", "shell_exec")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		var reply struct {
			Error struct {
				Message string
				Data    map[string]any
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != http.StatusOK ||
			reply.Error.Message != "sealed local original is not supported on native MCP" || reply.Error.Data["executed"] != false {
			t.Fatalf("request did not fail closed at the native ingress: HTTP %d", w.Code)
		}
		if len(s.shellJobs) != 0 {
			t.Fatal("native refusal left a queued command")
		}
	}
}
