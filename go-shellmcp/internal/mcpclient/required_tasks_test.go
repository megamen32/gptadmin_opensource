package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestModernChildMissingTasksCapabilityIsStructuredAndNeverRetried(t *testing.T) {
	tests := []struct {
		name       string
		code       int
		extensions map[string]any
		want       bool
	}{
		{"explicit tasks refusal", -32021, map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}, true},
		{"message alone is insufficient", -32021, nil, false},
		{"wrong extension", -32021, map[string]any{"io.modelcontextprotocol/ui": map[string]any{}}, false},
		{"wrong RPC error", -32603, map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req rpcRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{
					"code": tc.code, "message": "Missing required Tasks capability", "data": map[string]any{"requiredCapabilities": map[string]any{"extensions": tc.extensions}},
				}})
			}))
			defer server.Close()
			c := New()
			defer c.CloseAll()
			agent := supervisor.Agent{Ref: "task-boundary", Transport: "streamable-http", URL: server.URL, ProtocolVersion: modernProtocolVersion, Enabled: true}
			result, err := c.CallTool(context.Background(), agent, "effect", nil)
			if err == nil || result != nil || calls.Load() != 1 {
				t.Fatalf("unexpected result=%v error=%v calls=%d", result, err, calls.Load())
			}
			var refused interface{ RequiresTasks() bool }
			if got := errors.As(err, &refused) && refused.RequiresTasks(); got != tc.want {
				t.Fatalf("reported Tasks prerequisite=%v, want %v from %v", got, tc.want, err)
			}
		})
	}
}
