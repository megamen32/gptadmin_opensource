package hub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type personalReader struct{ localSchemaReaderStub }

func (*personalReader) DirectChildTools(_ context.Context, args map[string]any) (map[string]any, error) {
	if firstString(args, "_connection_scope") == "" || firstString(args, "_connection_instance") != "generation" {
		return nil, fmt.Errorf("unmanaged")
	}
	return map[string]any{"structuredContent": map[string]any{"tools": []map[string]any{{"name": "userio.messages.scheduled_list", "inputSchema": map[string]any{"type": "object"}}}}}, nil
}

func TestReconnectedOAuthOwnerDiscoversOnlyOwnPersonalMCP(t *testing.T) {
	s := managedProbeFixture(t)
	child := mapValue(sliceValue(s.agents["shell:probe"].Meta["mcp_agents"])[0])
	child["owner_profile_id"] = "owner-superuser"
	s.accessProfiles["owner-superuser"] = AccessProfile{ID: "owner-superuser", Version: 1, AccessMode: accessModeFull, AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}}
	claims := map[string]any{"client_id": "fixture", "jti": "oauth-token", "access_mode": "full", "scope": "gptadmin.read gptadmin.exec"}
	for _, role := range []string{"client", "owner", "client"} {
		s.oauthClients[oauthConnectionID(claims)] = oauthClientMetadata{Role: role}
		r := requestWithAuthClaims(httptest.NewRequest("POST", "/mcp", nil), claims)
		if !s.bindAuthenticatedAccessProfile(httptest.NewRecorder(), r, claims) {
			t.Fatal("auth")
		}
		if _, bound := AccessProfileFromRequest(r); bound {
			t.Fatal("must not change unrestricted OAuth profile binding")
		}
		result := mapValue(s.appsSDKCallRawForRequest(r, "discover", map[string]any{"query": "private"}))
		found := false
		for _, row := range outputRows(result["servers"]) {
			if firstString(mapValue(row), "server_id") == "mcp:shell:probe:private" {
				found = true
			}
		}
		if found != (role == "owner") {
			t.Errorf("role %s discovery=%v", role, found)
		}
	}
}

func TestOwnerRootPersonalChild(t *testing.T) {
	s := managedProbeFixture(t)
	s.cfg.OAuthClientSecret = "fixture-signing-key"
	s.agents["shell:probe"].Meta["approved"] = true
	child := mapValue(sliceValue(s.agents["shell:probe"].Meta["mcp_agents"])[0])
	child["catalog_config_digest"] = "fixture-credential"
	s.localExecutors = map[string]map[string]string{"shell:probe": {"server_id": "executor"}}
	s.localExecutorTokens = map[string]string{"shell:probe": "fixture-token"}
	s.nodeRuntime = &personalReader{}
	const target = "mcp:shell:probe:private"
	for _, tc := range []struct {
		profile, role string
		want          bool
	}{{"probe-owner", "", false}, {"other-owner", "owner", false}, {"probe-owner", "owner", true}} {
		record := s.managedMCP[tc.profile]
		record.Role = tc.role
		s.managedMCP[tc.profile] = record
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+tc.profile)
		if !s.mcpAuth(httptest.NewRecorder(), r) {
			t.Fatal("auth")
		}
		args := map[string]any{"target": target, "query": "userio.messages.scheduled_list"}
		schema := mapValue(s.appsSDKCallRawForRequest(r, "schema", args))
		if (schema["status"] == "completed") != tc.want {
			t.Errorf("schema: owner=%v status=%v", tc.want, schema["status"])
		}
		rows, _ := s.childSearchCatalogForRequest(r, target)
		if (len(rows) > 0) != tc.want {
			t.Errorf("catalog: owner=%v rows=%d", tc.want, len(rows))
		}
		global, _ := s.childSearchCatalogForRequest(r, "")
		if (len(global) > 0) != tc.want {
			t.Errorf("unfiltered search: owner=%v rows=%d", tc.want, len(global))
		}
		resp, status := s.executeMCPTool(r, target, "userio.accounts.list", map[string]any{}, true, time.Second, "")
		if !tc.want {
			if status != http.StatusForbidden {
				t.Errorf("unexpected call status %d", status)
			}
			continue
		}
		s.mu.Lock()
		job := s.shellJobs[firstString(resp, "job_id")]
		valid := job != nil && job.ToolName == "mcp_call" && firstString(job.Arguments, "_connection_scope") != "" && firstString(job.Arguments, "_connection_instance") == "generation"
		s.mu.Unlock()
		if !valid {
			t.Errorf("missing scoped call, HTTP %d", status)
		}
		s.mu.Lock()
		child["catalog_digest"] = "changed"
		s.mu.Unlock()
		cache := s.childSearchCache()
		cache.refreshParent(s, "shell:probe")
		deadline := time.Now().Add(time.Second)
		for {
			result := s.searchToolsForRequest(r, map[string]any{"query": "userio.messages.scheduled_list"})
			if searchContainsName(result, "userio.messages.scheduled_list") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("personal catalog not refreshed by heartbeat")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func TestScheduledToolSearch(t *testing.T) {
	i, err := newToolSearchIndex()
	if err != nil {
		t.Fatal(err)
	}
	defer i.db.Close()
	var rows []map[string]any
	for n := 0; n < 120; n++ {
		rows = append(rows, map[string]any{"target": "other", "name": fmt.Sprintf("message_send_%d", n), "description": "Telegram сообщения"})
	}
	for _, name := range []string{"messages.scheduled_cancel", "messages.scheduled_edit", "messages.schedule", "messages.scheduled_list", "accounts.list", "messages.send"} {
		rows = append(rows, map[string]any{"target": "private", "name": "userio." + name})
	}
	for query, want := range map[string]string{"userio.messages.scheduled_list": "messages.scheduled_list", "показать отложенные посты Telegram": "messages.scheduled_list", "поставить публикацию на завтра": "messages.schedule", "перенести запланированный пост": "messages.scheduled_edit", "отменить отложенный пост": "messages.scheduled_cancel", "список аккаунтов": "accounts.list", "reschedule a post": "messages.scheduled_edit", "list scheduled messages": "messages.scheduled_list"} {
		hits, err := i.search(query, "", 3, rows)
		if err != nil || len(hits) == 0 || hits[0]["name"] != "userio."+want {
			t.Errorf("%q: %v %v", query, hits, err)
		}
	}
	if hits, err := i.search("userio.messages.scheduled_list", "other", 3, rows); err != nil || len(hits) != 0 {
		t.Error("exact tool leaked into unrelated results")
	}
}
