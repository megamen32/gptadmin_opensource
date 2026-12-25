package hub

import (
	"strings"
	"testing"
	"time"
)

// Black-box checks for B2: a generated NAME.new inherits the site binding of
// the current NAME when the caller does not give it.

// siteSecretForTest saves a remembered secret with a site, an account, a label and an environment name.
func siteSecretForTest(t *testing.T, s *Server, name, value string) string {
	t.Helper()
	_, token, err := s.secretStore.createNamedRequest(generateOwner(), "Router", "ROUTER_SECRET", time.Minute, false,
		SecretRequestMeta{Name: name, Scope: []string{"router.example"}, Account: "admin", Remember: true})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := s.secretStore.ConsumeRequest(token, value)
	if err != nil {
		t.Fatal(err)
	}
	return ref.Ref
}

func statusCallForTest(t *testing.T, s *Server, arguments string) string {
	t.Helper()
	resp := callSecretMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"secret_status","arguments":`+arguments+`}}`)
	if resp.Code != 200 {
		t.Fatalf("secret_status %s: HTTP %d %s", arguments, resp.Code, resp.Body.String())
	}
	return resp.Body.String()
}

// B2: generate with a name that exists copies scope, account, label and env_name into NAME.new.
func TestMCPSecretGenerateNewInheritsSiteBindingOfCurrent(t *testing.T) {
	s := newSecretTestServer(t)
	siteSecretForTest(t, s, "router-admin", "old-current-value")
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`); callFailed(code, body) {
		t.Fatalf("generate: %d %s", code, body)
	}
	listed := statusCallForTest(t, s, `{"name":"router-admin.new"}`)
	for _, want := range []string{`"router.example"`, `"admin"`, `"Router"`} {
		if !strings.Contains(unescapeMarks(listed), want) {
			t.Fatalf("NAME.new lost %s: %s", want, listed)
		}
	}
	newRef := refByName(t, s, "router-admin.new")
	if byRef := statusCallForTest(t, s, `{"secret_ref":"`+newRef+`"}`); !strings.Contains(byRef, `"env_name":"ROUTER_SECRET"`) {
		t.Fatalf("NAME.new lost env_name: %s", byRef)
	}
}
