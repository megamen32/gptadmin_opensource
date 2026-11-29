package hub

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSecretDiscoveryContract(t *testing.T) {
	s := newSecretTestServer(t)
	for _, query := range []string{"password", "secret", "api key", "need token from user"} {
		tool := "discover"
		if query == "need token from user" {
			tool = "search"
		}
		response := callSecretMCP(t, s, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{"query":%q}}}`, tool, query))
		var body struct {
			Result struct{ StructuredContent map[string]any }
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		content := body.Result.StructuredContent
		rows := []any{content["suggested_tool"]}
		if tool == "search" {
			rows = outputRows(content["results"])
		}
		found := false
		for _, entry := range rows {
			row := mapValue(entry)
			if row["target"] == "hub" && row["name"] == "secret_request" && strings.Contains(firstString(row, "call", "description"), `secret_request({label:"Database password"})`) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s(%q) lacks secret_request call example", tool, query)
		}
	}
	if !strings.Contains(agentMap, secretRequestRule) || !strings.Contains(s.startupInstructionsTextForRequest(nil), secretRequestRule) {
		t.Error("initialize lacks secret request rule")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", nil))
	var denial map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &denial); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 401 || !strings.Contains(firstString(denial, "next_step"), "secret_request") {
		t.Errorf("HTTP %d lacks credential hint", rec.Code)
	}
}
