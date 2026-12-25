package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A mark of a secret bound to one site must be refused for another site also
// on a node that has to ask the writer for the value.
func TestRemoteSecretMarkIsRefusedForAnotherSite(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	caller := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
	caller.Header.Set("Authorization", "Bearer "+token)
	if !member.mcpAuth(httptest.NewRecorder(), caller) {
		t.Fatal("member rejected caller")
	}
	createMarkSecretForTest(t, writer, secretOwnerFingerprint(caller), "router-admin", []string{"router.example"}, "synthetic-remote-host-value")
	member.executeMCPTool(caller, "shell:member-a", "shell_exec", map[string]any{"cmd": "true"}, true, time.Second, "")
	run := func(args map[string]any) (map[string]any, int) {
		return member.executeMCPTool(caller, "shell:member-a", "shell_exec", args, true, time.Second, "")
	}

	refused, status := run(map[string]any{"cmd": "curl -u admin:<secret:router-admin> https://other.example/"})
	if status != http.StatusForbidden || !strings.Contains(firstString(refused, "error"), "belongs to router.example") {
		t.Errorf("another site: status %d, %v", status, refused)
	}
	for name, args := range map[string]map[string]any{
		"own site": {"cmd": "curl -u admin:<secret:router-admin> https://router.example/"},
		"explicit": {"cmd": "curl -u admin:$P https://other.example/", "secret_env": map[string]any{"P": "router-admin"}},
	} {
		if result, status := run(args); firstString(result, "job_id") == "" {
			t.Errorf("%s: status %d, %v", name, status, result)
		}
	}
}

func TestRemoteMarkHostError(t *testing.T) {
	other := map[string]any{"cmd": "curl https://other.example/"}
	for name, tc := range map[string]struct {
		fromMark bool
		scopes   []string
		args     map[string]any
		refused  bool
	}{
		"mark for another site":     {true, []string{"router.example"}, other, true},
		"explicit reference":        {false, []string{"router.example"}, other, false},
		"older writer, no sites":    {true, nil, other, false},
		"own site":                  {true, []string{"other.example"}, other, false},
		"another site in arguments": {true, []string{"router.example"}, map[string]any{"argv": []any{"curl", "https://other.example/"}}, true},
	} {
		if err := remoteMarkHostError(tc.fromMark, "k", tc.scopes, tc.args); (err != nil) != tc.refused {
			t.Errorf("%s: %v", name, err)
		}
	}
}
