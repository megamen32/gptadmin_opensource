package mcpclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestChildHTTPResponseLimit(t *testing.T) {
	data := `{"jsonrpc":"2.0","id":1,"result":{"text":"` + strings.Repeat("x", 80000) + `"}}`
	for _, tc := range []struct {
		limit     int64
		wantError bool
	}{{100000, false}, {70000, true}} {
		resp := &http.Response{Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(data))}
		result, err := readMatchingRPCResponseWithLimit(resp, 1, tc.limit)
		if (err != nil) != tc.wantError {
			t.Fatalf("limit=%d err=%v", tc.limit, err)
		}
		if err == nil && len(result.Result["text"].(string)) != 80000 {
			t.Fatal("business data changed")
		}
	}
}
func TestRealChildHTTPConsumerRespectsConfiguredLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid request")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}}
		if req.Method == "tools/call" {
			result = map[string]any{"text": strings.Repeat("x", 80000)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer server.Close()
	for _, tc := range []struct {
		limit     int64
		wantError bool
	}{{100000, false}, {70000, true}} {
		c := New()
		c.SetResponseLimit(tc.limit)
		got, err := c.CallTool(context.Background(), supervisor.Agent{Ref: "fixture", Transport: "streamable-http", URL: server.URL, Enabled: true}, "echo", nil)
		if (err != nil) != tc.wantError {
			t.Fatalf("limit=%d err=%v", tc.limit, err)
		}
		if err == nil && len(got["text"].(string)) != 80000 {
			t.Fatal("business output changed")
		}
		c.CloseAll()
	}
}

func TestChildSSEMultilineLimit(t *testing.T) {
	input := "data: " + strings.Repeat("x", 100) + "\ndata: " + strings.Repeat("y", 100) + "\n\n"
	if _, err := readSSEDataWithLimit(newSSEScannerWithLimit(strings.NewReader(input), 150), 150); err == nil {
		t.Fatal("multiline event exceeded limit")
	}
}

func TestChildStdioResponseLimit(t *testing.T) {
	data := `{"jsonrpc":"2.0","id":1,"result":{"text":"` + strings.Repeat("x", 80000) + `"}}` + "\n"
	for _, tc := range []struct {
		limit     int64
		wantError bool
	}{{100000, false}, {70000, true}} {
		limited := &io.LimitedReader{R: strings.NewReader(data), N: tc.limit + 1}
		result, err := readMatchingStdioResponseWithLimit(json.NewDecoder(limited), limited, 1, tc.limit)
		if (err != nil) != tc.wantError {
			t.Fatalf("limit=%d err=%v", tc.limit, err)
		}
		if err == nil && len(result.Result["text"].(string)) != 80000 {
			t.Fatal("business data changed")
		}
	}
}
func TestRealChildStdioConsumerRespectsConfiguredLimit(t *testing.T) {
	program := `import json,sys
for line in sys.stdin:
 req=json.loads(line)
 if 'id' not in req: continue
 result={'protocolVersion':'2025-03-26','capabilities':{}} if req['method']=='initialize' else {'text':'x'*80000}
 print(json.dumps({'jsonrpc':'2.0','id':req['id'],'result':result}),flush=True)
`
	for _, tc := range []struct {
		limit     int64
		wantError bool
	}{{100000, false}, {70000, true}} {
		c := New()
		c.SetResponseLimit(tc.limit)
		agent := supervisor.Agent{Ref: "fixture", Transport: "stdio", Command: "python3", Args: []string{"-u", "-c", program}, Enabled: true}
		got, err := c.CallTool(context.Background(), agent, "echo", nil)
		if (err != nil) != tc.wantError {
			t.Fatalf("limit=%d err=%v", tc.limit, err)
		}
		if err == nil && len(got["text"].(string)) != 80000 {
			t.Fatal("business output changed")
		}
		c.CloseAll()
	}
}
