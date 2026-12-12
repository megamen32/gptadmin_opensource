package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCatalogHTTPCallerProjections(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "ctl", OAuthClientSecret: "fixture-secret", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"})
	defer s.Close()
	for _, tc := range []struct{ name, tool string }{{"search-only", "search"}, {"exec-only", "exec"}} {
		s.accessProfiles[tc.name] = AccessProfile{ID: tc.name, Name: tc.name, AccessMode: accessModeFull, ApprovalMode: approvalModeUnrestricted, AllowedTargets: []string{"hub"}, AllowedTools: []string{tc.tool}, Version: 1, UpdatedAt: time.Now()}
	}
	searchToken := networkProxyMCPToken(t, s, "search-only")
	execToken := networkProxyMCPToken(t, s, "exec-only")
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	for _, tc := range []struct{ token, want, absent, version string }{{searchToken, "search", "exec", mcpProtocolVersion}, {execToken, "exec", "search", mcpProtocolVersion}, {searchToken, "search", "exec", "2025-11-25"}, {execToken, "exec", "search", "2025-11-25"}} {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
		r, _ := http.NewRequest(http.MethodPost, server.URL+"/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tc.token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("MCP-Protocol-Version", tc.version)
		if tc.version == mcpProtocolVersion {
			r.Header.Set("Mcp-Method", "tools/list")
		}
		resp, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		var env map[string]any
		err = json.NewDecoder(resp.Body).Decode(&env)
		resp.Body.Close()
		result := mapValue(env["result"])
		names := map[string]bool{}
		for _, item := range sliceValue(result["tools"]) {
			names[firstString(mapValue(item), "name")] = true
		}
		if err != nil || resp.StatusCode != 200 || !names[tc.want] || names[tc.absent] {
			t.Fatalf("projection %s: status=%d names=%v error=%v", tc.want, resp.StatusCode, names, env["error"])
		}
		if tc.version == mcpProtocolVersion && result["cacheScope"] != "private" {
			t.Fatal("caller-specific catalog is not private")
		}
		if tc.version != mcpProtocolVersion && result["cacheScope"] != nil {
			t.Fatal("legacy catalog leaked modern fields")
		}
	}
}

func TestCatalogWireVersionBoundaries(t *testing.T) {
	s := New(Config{CtlToken: "ctl", DefaultTimeout: 1, PollMaxTimeout: 1})
	for _, method := range []string{"server/discover", "tools/list", "resources/list"} {
		t.Run(method, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{}}`
			modern := mcpV2Request(t, s, method, body)
			if modern["resultType"] != "complete" || modern["cacheScope"] != "private" || modern["ttlMs"] == nil {
				t.Fatalf("modern %s: %v", method, modern)
			}
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer ctl")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("MCP-Protocol-Version", "2025-03-26")
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			var envelope map[string]any
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &envelope) != nil || envelope["error"] != nil {
				t.Fatalf("legacy status=%d body=%s", rec.Code, rec.Body.String())
			}
			legacy := mapValue(envelope["result"])
			for _, key := range []string{"resultType", "ttlMs", "cacheScope"} {
				if _, ok := legacy[key]; ok {
					t.Fatalf("legacy %s leaked %s", method, key)
				}
			}
		})
	}
}

func TestTargetCatalogRelayWire(t *testing.T) {
	s := New(Config{CtlToken: "ctl", RelayAgentToken: "relay", DefaultTimeout: 3 * time.Second, PollMaxTimeout: time.Second})
	h := s.Handler()
	postHubJSON(t, s, "/mcp-relay/register", "relay", `{"agent_id":"demo","name":"Demo","capabilities":["tools/list","prompts/get"]}`)
	for _, tc := range []struct {
		name, method, version, upstream, wantType string
		cache                                     bool
	}{
		{"modern list", "tools/list", "2026-07-28", `{"tools":[]}`, "complete", true},
		{"legacy list", "tools/list", "2025-03-26", `{"tools":[]}`, "", false},
		{"modern prompt", "prompts/get", "2026-07-28", `{"messages":[]}`, "complete", false},
		{"input required", "tools/list", "2026-07-28", `{"resultType":"input_required"}`, "input_required", false},
		{"extension", "tools/list", "2026-07-28", `{"resultType":"task"}`, "task", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":1,"method":"` + tc.method + `","params":{"name":"example"}}`
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				r := httptest.NewRequest(http.MethodPost, "/server/demo/mcp", strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer ctl")
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("MCP-Protocol-Version", tc.version)
				if tc.version == "2026-07-28" {
					r.Header.Set("Mcp-Method", tc.method)
					if tc.method == "prompts/get" {
						r.Header.Set("Mcp-Name", "example")
					}
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				done <- w
			}()
			poll := httptest.NewRequest(http.MethodGet, "/mcp-relay/poll/demo?timeout=1", nil)
			poll.Header.Set("Authorization", "Bearer relay")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, poll)
			var job map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil || firstString(job, "id") == "" {
				t.Fatalf("poll: %s (%v)", w.Body.String(), err)
			}
			postHubJSON(t, s, "/mcp-relay/result/demo", "relay", `{"id":"`+firstString(job, "id")+`","result":`+tc.upstream+`}`)
			select {
			case w = <-done:
			case <-time.After(4 * time.Second):
				t.Fatal("relay timed out")
			}
			var envelope map[string]any
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &envelope) != nil || envelope["error"] != nil {
				t.Fatalf("response %d: %s", w.Code, w.Body.String())
			}
			result := mapValue(envelope["result"])
			if firstString(result, "resultType") != tc.wantType {
				t.Fatalf("resultType: %v", result)
			}
			_, hasTTL := result["ttlMs"]
			_, hasScope := result["cacheScope"]
			if hasTTL != tc.cache || hasScope != tc.cache || tc.cache && result["cacheScope"] != "private" {
				t.Fatalf("cache fields: %v", result)
			}
		})
	}
}

func TestCatalogResultDoesNotMutateOrOverwriteExtensions(t *testing.T) {
	for _, tc := range []struct {
		modern     bool
		resultType string
		wantType   string
	}{
		{true, "input_required", "input_required"}, {true, "task", "task"}, {false, "complete", ""},
	} {
		in := map[string]any{"resultType": tc.resultType, "ttlMs": 7, "cacheScope": "public", "tools": []any{}}
		out := catalogResultForVersion(in, "tools/list", tc.modern, 10, "private")
		if firstString(out, "resultType") != tc.wantType || out["ttlMs"] != nil || out["cacheScope"] != nil || in["ttlMs"] != 7 || in["cacheScope"] != "public" {
			t.Fatalf("%+v: input=%v output=%v", tc, in, out)
		}
	}
	upstream := catalogResultForVersion(map[string]any{"ttlMs": 0, "tools": []any{}}, "tools/list", true, 30000, "private")
	if upstream["ttlMs"] != 0 {
		t.Fatalf("upstream cache freshness extended: %v", upstream)
	}
}
