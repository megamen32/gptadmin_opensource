package hub

import (
	"strings"
	"testing"
)

// Black-box checks at /mcp: a scope lookup without a name finds the current
// secret after generate and after promote, and secret_status lists all of them.

func scopeRequestForTest(t *testing.T, s *Server) string {
	t.Helper()
	resp := callSecretMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"secret_request","arguments":{"scope":"router.example"}}}`)
	if resp.Code != 200 {
		t.Fatalf("secret_request scope: HTTP %d %s", resp.Code, resp.Body.String())
	}
	return resp.Body.String()
}

func TestMCPSecretRequestScopeFindsCurrentAfterGenerateAndPromote(t *testing.T) {
	s := newSecretTestServer(t)
	siteSecretForTest(t, s, "router-admin", "old-current-value")
	current := refByName(t, s, "router-admin")
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`); callFailed(code, body) {
		t.Fatalf("generate: %d %s", code, body)
	}
	if body := scopeRequestForTest(t, s); strings.Contains(body, `"status":"choose"`) || !strings.Contains(body, `"secret_ref":"`+current+`"`) {
		t.Fatalf("after generate the scope lookup must find the current secret: %s", body)
	}
	listed := statusCallForTest(t, s, `{"scope":"router.example"}`)
	if !strings.Contains(listed, `"count":2`) {
		t.Fatalf("secret_status must still list current and NAME.new: %s", listed)
	}

	if code, body := promoteCall(t, s, "router-admin"); callFailed(code, body) {
		t.Fatalf("promote: %d %s", code, body)
	}
	promoted := refByName(t, s, "router-admin")
	if body := scopeRequestForTest(t, s); strings.Contains(body, `"status":"choose"`) || !strings.Contains(body, `"secret_ref":"`+promoted+`"`) {
		t.Fatalf("after promote the scope lookup must find NAME, not NAME.old: %s", body)
	}
	if listed := statusCallForTest(t, s, `{"scope":"router.example"}`); !strings.Contains(listed, `"count":2`) {
		t.Fatalf("secret_status must still list NAME and NAME.old: %s", listed)
	}
}
