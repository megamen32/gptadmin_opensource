package hub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWithChildOAuthRedirect(t *testing.T) {
	args := map[string]any{"action": "oauth_start", "ref": "lin"}
	got := withChildOAuthRedirect("control:node-100", "mcp_manage", args, "https://mcp.example/")
	if got["redirect_uri"] != "https://mcp.example/oauth/child-callback/node-100" || args["redirect_uri"] != nil {
		t.Fatalf("got %v (input mutated? %v)", got, args)
	}
	if got := withChildOAuthRedirect("shell:node-100", "mcp_manage", args, "https://mcp.example"); got["redirect_uri"] != "https://mcp.example/oauth/child-callback/node-100" {
		t.Fatalf("shell target must get the Hub callback too: %v", got)
	}
	if out := withChildOAuthRedirect("mcp:shell:h:lin", "mcp_manage", args, "https://x"); out["redirect_uri"] != nil {
		t.Fatal("child targets are not host mcp_manage")
	}
	if out := withChildOAuthRedirect("control:h", "mcp_manage", map[string]any{"action": "oauth_state"}, "https://x"); out["redirect_uri"] != nil {
		t.Fatal("only oauth_start gets a redirect")
	}
	if out := withChildOAuthRedirect("control:h", "mcp_manage", args, "http://127.0.0.1:9001"); out["redirect_uri"] != nil {
		t.Fatal("non-HTTPS origin must not be used")
	}
}

func TestChildOAuthCallbackRelaysStateAndCodeToExecutor(t *testing.T) {
	host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": "MCP OAuth authorization completed"}}, "structuredContent": map[string]any{"ref": "lin", "completed": true}}, nil
	})
	req := httptest.NewRequest(http.MethodGet, "/oauth/child-callback/fixture?state=abc&code=xyz", nil)
	rec := httptest.NewRecorder()
	host.server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Authorization completed") {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body.String())
	}
	calls := host.agent.callsFor("mcp_manage")
	if len(calls) != 1 {
		t.Fatalf("executor calls: %v", host.agent.calls)
	}
	args := mapValue(calls[0]["args"])
	if args["action"] != "oauth_complete" || args["state"] != "abc" || args["code"] != "xyz" {
		t.Fatalf("relayed args: %v", args)
	}
	bad := httptest.NewRecorder()
	host.server.Handler().ServeHTTP(bad, httptest.NewRequest(http.MethodGet, "/oauth/child-callback/..%2Fetc?state=a&code=b", nil))
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("bad host accepted: %d", bad.Code)
	}
}

func TestChildOAuthCallbackReportsExecutorFailure(t *testing.T) {
	host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
		return nil, fmt.Errorf("OAuth callback state is invalid or expired")
	})
	rec := httptest.NewRecorder()
	host.server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/child-callback/fixture?state=bogus&code=x", nil))
	if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "Authorization completed") {
		t.Fatalf("bogus state reported success: %d %s", rec.Code, rec.Body.String())
	}
}
