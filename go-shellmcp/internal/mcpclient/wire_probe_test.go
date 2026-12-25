package mcpclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

// probedChild is a shell server whose answer to server/discover is given. The
// file at starts gets one line for every process.
func probedChild(t *testing.T, discover string) (supervisor.Agent, string) {
	t.Helper()
	dir := t.TempDir()
	script, starts := filepath.Join(dir, "child.sh"), filepath.Join(dir, "starts")
	body := `#!/bin/sh
echo started >> "$STARTS"
id() { printf '%s' "$1" | sed -E 's/.*"id":("[^"]*"|[0-9]+).*/\1/'; }
while IFS= read -r line; do
 case "$line" in
  *'"method":"server/discover"'*) ` + discover + ` ;;
  *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18","capabilities":{}}}\n' "$(id "$line")" ;;
  *'"method":"tools/list"'*)
   case "$line" in *2026-07-28*) era=modern ;; *) era=legacy ;; esac
   printf '{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"%s","inputSchema":{"type":"object"}}]}}\n' "$(id "$line")" "$era" ;;
 esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return supervisor.Agent{Ref: "probed", Transport: "stdio", Command: script, Enabled: true, Env: map[string]string{"STARTS": starts}}, starts
}

func TestStdioChildProtocolIsFoundWithoutConfiguration(t *testing.T) {
	const modern = `'{"jsonrpc":"2.0","id":%s,"result":{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{}}}\n' "$(id "$line")"`
	for name, tc := range map[string]struct {
		discover, era  string
		starts, second int // processes after the first and after a second start
	}{
		"answers":           {`printf ` + modern, "modern", 1, 2},
		"answers slowly":    {`sleep 1; printf ` + modern, "modern", 1, 2},
		"unknown method":    {`printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"no"}}\n' "$(id "$line")"`, "legacy", 1, 2},
		"odd success":       {`printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$(id "$line")"`, "legacy", 1, 2},
		"silent":            {`:`, "legacy", 1, 2},
		"late unknown":      {`{ sleep 1; printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"no"}}\n' "$(id "$line")"; } &`, "legacy", 1, 2},
		"exits on surprise": {`exit 3`, "legacy", 2, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			agent, starts := probedChild(t, tc.discover)
			for _, want := range []int{tc.starts, tc.second} {
				c := New()
				defer c.CloseAll()
				for range 3 {
					tools, err := c.ListTools(context.Background(), agent)
					if err != nil || len(tools) != 1 || tools[0]["name"] != tc.era {
						t.Fatalf("tools=%v err=%v, want %s", tools, err, tc.era)
					}
					time.Sleep(400 * time.Millisecond)
				}
				raw, _ := os.ReadFile(starts)
				if got := strings.Count(string(raw), "started"); got != want {
					t.Fatalf("%d processes, want %d", got, want)
				}
			}
		})
	}
}

func TestStdioChildThatNeverStartsReportsItsOwnError(t *testing.T) {
	agent, _ := probedChild(t, `exit 3`)
	agent.Command = "/bin/false"
	if _, err := New().ListTools(context.Background(), agent); err == nil {
		t.Fatal("a dead child was accepted")
	}
}

func TestSilentHTTPChildIsWaitedForOnce(t *testing.T) {
	var probes, starts, refuse atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "server/discover":
			probes.Add(1)
			<-r.Context().Done()
			return
		case "initialize":
			starts.Add(1)
			if refuse.Load() != 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2025-06-18", "tools": []any{}}})
	}))
	defer server.Close()
	agent := supervisor.Agent{Ref: "silent", Transport: "streamable-http", URL: server.URL, Enabled: true}
	connect := func() error {
		c := New()
		defer c.CloseAll()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := c.ListTools(ctx, agent)
		return err
	}
	for range 3 {
		if err := connect(); err != nil {
			t.Fatal(err)
		}
	}
	if probes.Load() != 1 || starts.Load() != 3 {
		t.Fatalf("%d probes, %d connections", probes.Load(), starts.Load())
	}
	// A server that no longer accepts initialize may have been updated.
	refuse.Store(1)
	if connect() == nil {
		t.Fatal("a refused initialize must fail")
	}
	refuse.Store(0)
	if err := connect(); err != nil || probes.Load() != 2 {
		t.Fatalf("%d probes, err=%v", probes.Load(), err)
	}
}

func TestHTTPChildProtocolIsFoundWithoutConfiguration(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		reply, want string
	}{
		"modern":       {200, `{"jsonrpc":"2.0","id":"server-discover","result":{"supportedVersions":["2026-07-28"]}}`, "server/discover tools/list:2026-07-28"},
		"old":          {400, `Bad Request: No valid session ID provided`, "server/discover initialize notifications/initialized tools/list:2025-06-18"},
		"old, not 4xx": {200, `{"jsonrpc":"2.0","id":"server-discover","error":{"code":-32601,"message":"no"}}`, "server/discover initialize notifications/initialized tools/list:2025-06-18"},
		"other modern": {400, `{"jsonrpc":"2.0","id":"server-discover","error":{"code":-32022,"message":"no","data":{"supported":["2027-01-01"]}}}`, "server/discover initialize notifications/initialized tools/list:2025-06-18"},
		"unauthorized": {401, ``, "server/discover"},
	} {
		t.Run(name, func(t *testing.T) {
			var seen []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req rpcRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				reply := map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2025-06-18", "tools": []any{}}}
				switch req.Method {
				case "server/discover":
					seen = append(seen, req.Method)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.reply))
				case "tools/list":
					seen = append(seen, req.Method+":"+r.Header.Get("MCP-Protocol-Version"))
					_ = json.NewEncoder(w).Encode(reply)
				default:
					seen = append(seen, req.Method)
					_ = json.NewEncoder(w).Encode(reply)
				}
			}))
			defer server.Close()
			agent := supervisor.Agent{Ref: "probed", Transport: "streamable-http", URL: server.URL, Enabled: true}
			c := New()
			defer c.CloseAll()
			_, err := c.ListTools(context.Background(), agent)
			if got := strings.Join(seen, " "); got != tc.want {
				t.Fatalf("seen %q, want %q (err=%v)", got, tc.want, err)
			}
			if IsAuthorizationRequired(err) != (tc.status == 401) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}
