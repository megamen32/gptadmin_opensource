package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A public child endpoint forwards resources/read to the owning executor's
// mcp_request and returns the child's MCP Apps view with its _meta unchanged.
func TestChildEndpointForwardsMCPAppsResourceRead(t *testing.T) {
	const uri = "ui://dom-mirror/browser-v1.html"
	s, child := childSchemaFixture(t, t.TempDir())
	s.cfg.DefaultTimeout = 5 * time.Second
	view := map[string]any{"contents": []any{map[string]any{"uri": uri, "mimeType": "text/html;profile=mcp-app", "text": "<!doctype html><p>view</p>",
		"_meta": map[string]any{"ui": map[string]any{"prefersBorder": true, "csp": map[string]any{"connectDomains": []any{}}}}}}}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "resources/read", "params": map[string]any{"uri": uri}})
		r := httptest.NewRequest(http.MethodPost, "/server/"+exposedAgentSlug(child)+"/mcp", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture-owner")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		done <- w
	}()

	var id string
	deadline := time.Now().Add(3 * time.Second)
	for id == "" && time.Now().Before(deadline) {
		s.mu.Lock()
		for jobID, job := range s.shellJobs {
			if job.ToolName == "mcp_request" {
				if job.Arguments["ref"] != "fixture-child" || job.Arguments["method"] != "resources/read" || mapValue(job.Arguments["params"])["uri"] != uri {
					t.Errorf("mcp_request arguments changed: %#v", job.Arguments)
				}
				id = jobID
			}
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	if id == "" {
		t.Fatal("resources/read was not queued to the parent executor as mcp_request")
	}
	finishChildSchema(t, s, id, map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": "Child MCP request completed"}},
		"structuredContent": map[string]any{"ref": "fixture-child", "method": "resources/read", "result": view},
	})
	w := <-done
	var reply map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("invalid reply %d: %s", w.Code, w.Body.String())
	}
	contents := sliceValue(mapValue(reply["result"])["contents"])
	if len(contents) != 1 {
		t.Fatalf("view not returned: %s", w.Body.String())
	}
	item := mapValue(contents[0])
	if item["mimeType"] != "text/html;profile=mcp-app" || item["uri"] != uri || mapValue(mapValue(item["_meta"])["ui"])["prefersBorder"] != true {
		t.Fatalf("view or its _meta changed: %#v", item)
	}
}

func TestChildResourceResultIsPure(t *testing.T) {
	raw := map[string]any{"status": "completed", "response": map[string]any{"structuredContent": map[string]any{"ref": "c", "result": map[string]any{"resources": []any{}}}}}
	if got, ok := childResourceResult(raw); !ok || got["resources"] == nil {
		t.Fatalf("result not extracted: %#v", got)
	}
	if _, ok := childResourceResult(map[string]any{"status": "completed"}); ok {
		t.Fatal("empty receipt reported a result")
	}
}

// An MCP Apps view polls the child through the Hub; its result _meta (the
// DOM frame) must survive the child endpoint unchanged.
func TestChildEndpointKeepsToolResultMeta(t *testing.T) {
	s, child := childSchemaFixture(t, t.TempDir())
	s.cfg.DefaultTimeout = 5 * time.Second
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 8, "method": "tools/call", "params": map[string]any{"name": "browser_snapshot", "arguments": map[string]any{"session_id": "s1"}}})
		r := httptest.NewRequest(http.MethodPost, "/server/"+exposedAgentSlug(child)+"/mcp", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture-owner")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		done <- w
	}()
	var id string
	for deadline := time.Now().Add(3 * time.Second); id == "" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		s.mu.Lock()
		for jobID, job := range s.shellJobs {
			if job.ToolName == "mcp_call" {
				id = jobID
			}
		}
		s.mu.Unlock()
	}
	if id == "" {
		t.Fatal("tools/call was not queued as mcp_call")
	}
	finishChildSchema(t, s, id, map[string]any{"structuredContent": map[string]any{"ref": "fixture-child", "name": "browser_snapshot", "result": map[string]any{
		"content": []any{map[string]any{"type": "text", "text": "{}"}}, "structuredContent": map[string]any{"ok": true},
		"_meta": map[string]any{"mirror": map[string]any{"seq": 3, "more": false}}}}})
	w := <-done
	var reply map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &reply)
	mirror := mapValue(mapValue(mapValue(reply["result"])["_meta"])["mirror"])
	if mirror["seq"] != float64(3) {
		t.Fatalf("result _meta.mirror lost: %s", w.Body.String())
	}
}
