package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Two owner connections share one identical authority. Only the presentation of
// tools/list may differ between them.
const (
	shortListConnection = "chatgpt-short"
	fullListConnection  = "chatgpt-full"
)

var shortToolList = []string{"discover", "schema", "exec", "job"}

func connectionToolListConfig(t *testing.T) Config {
	t.Helper()
	dir := t.TempDir()
	return Config{CtlToken: "ctl", ConfigDir: dir, RegistryStateFile: filepath.Join(dir, "registry_state.json"),
		OAuthClientSecret: "test-key", PublicOrigin: "https://hub.example", MCPResource: "https://hub.example"}
}

func connectionToolListHub(t *testing.T) (*Server, Config) {
	t.Helper()
	cfg := connectionToolListConfig(t)
	s := New(cfg)
	t.Cleanup(func() { _ = s.Close() })
	s.mu.Lock()
	for _, id := range []string{shortListConnection, fullListConnection} {
		s.oauthClients[id] = oauthClientMetadata{Role: "owner", CreatedAt: time.Now().Unix()}
	}
	err := s.saveOAuthClientsStateLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return s, cfg
}

func connectionToolListRPC(t *testing.T, s *Server, connection, method string, params map[string]any) map[string]any {
	t.Helper()
	token, err := s.signJWT(map[string]any{"sub": "admin", "client_id": connection, "scope": "gptadmin.read gptadmin.exec", "aud": "https://hub.example", "resource": "https://hub.example", "iss": "https://hub.example", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "kid": defaultJWTKeyID})
	if err != nil {
		t.Fatal(err)
	}
	return bearerToolListRPC(t, s, token, method, params)
}

func bearerToolListRPC(t *testing.T, s *Server, token, method string, params map[string]any) map[string]any {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(payload)))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: status=%d body=%s", method, w.Code, w.Body.String())
	}
	return body
}

func listedToolNames(body map[string]any) []string {
	names := []string{}
	for _, tool := range outputRows(mapValue(body["result"])["tools"]) {
		names = append(names, firstString(mapValue(tool), "name"))
	}
	return names
}

func setConnectionToolLists(t *testing.T, s *Server, lists map[string]any) (map[string]any, int) {
	t.Helper()
	current, status := s.callHubTool("settings_get", nil)
	if status != http.StatusOK {
		t.Fatalf("settings_get status=%d", status)
	}
	return s.callHubTool("settings_set", map[string]any{"settings": map[string]any{"connection_tool_lists": lists}, "expected_revision": current["revision"]})
}

func TestConnectionToolListShortensOnlyTheSelectedConnection(t *testing.T) {
	s, cfg := connectionToolListHub(t)
	list := func(s *Server, connection string) []string {
		return listedToolNames(connectionToolListRPC(t, s, connection, "tools/list", map[string]any{}))
	}
	full := list(s, fullListConnection)
	if len(full) <= len(shortToolList) || !slices.Contains(full, "search") || !reflect.DeepEqual(list(s, shortListConnection), full) {
		t.Fatalf("connections must start with one identical full catalog: %v", full)
	}

	// On: no restart, only the named connection changes.
	if result, status := setConnectionToolLists(t, s, map[string]any{shortListConnection: []any{"discover", "schema", "job", "exec"}}); status != http.StatusOK {
		t.Fatalf("enable status=%d %v", status, result)
	}
	if got := list(s, shortListConnection); !reflect.DeepEqual(got, shortToolList) {
		t.Fatalf("short connection tools/list=%v want %v", got, shortToolList)
	}
	if got := list(s, fullListConnection); !reflect.DeepEqual(got, full) {
		t.Fatalf("other connection changed: %v want %v", got, full)
	}

	// Authority is unchanged: a hidden facade still answers directly and exec
	// reaches the same tools.
	hidden := connectionToolListRPC(t, s, shortListConnection, "tools/call", map[string]any{"name": "search", "arguments": map[string]any{"query": "settings"}})
	if hidden["error"] != nil || mapValue(hidden["result"])["isError"] == true {
		t.Fatalf("hidden search lost authority: %v", hidden)
	}
	for _, connection := range []string{shortListConnection, fullListConnection} {
		reached := connectionToolListRPC(t, s, connection, "tools/call", map[string]any{"name": "exec", "arguments": map[string]any{"code": "const v = await mcp.call('hub','settings_get',{}); return 'revision=' + v.revision;"}})
		raw, _ := json.Marshal(reached)
		if !strings.Contains(string(raw), "revision=") {
			t.Fatalf("%s exec cannot reach a hidden tool: %s", connection, raw)
		}
	}

	// The choice is readable and survives a restart.
	restarted := New(cfg)
	defer restarted.Close()
	settings, _ := restarted.callHubTool("settings_get", nil)
	if got := stringSlice(mapValue(mapValue(settings["settings"])["connection_tool_lists"])[shortListConnection]); !reflect.DeepEqual(got, shortToolList) {
		t.Fatalf("readback after restart=%v", got)
	}
	if got := list(restarted, shortListConnection); !reflect.DeepEqual(got, shortToolList) {
		t.Fatalf("restart lost the short list: %v", got)
	}

	// Off: the full catalog returns.
	if result, status := setConnectionToolLists(t, s, map[string]any{}); status != http.StatusOK {
		t.Fatalf("disable status=%d %v", status, result)
	}
	if got := list(s, shortListConnection); !reflect.DeepEqual(got, full) {
		t.Fatalf("disabled connection tools/list=%v want %v", got, full)
	}
}

func TestConnectionToolListAppliesToManagedToken(t *testing.T) {
	s, _ := connectionToolListHub(t)
	token, record, err := s.issueManagedMCPToken("named", 7, s.cfg.PublicOrigin, s.cfg.PublicOrigin)
	if err != nil {
		t.Fatal(err)
	}
	if result, status := setConnectionToolLists(t, s, map[string]any{record.ID: []any{"exec", "job"}}); status != http.StatusOK {
		t.Fatalf("enable status=%d %v", status, result)
	}
	if got := listedToolNames(bearerToolListRPC(t, s, token, "tools/list", map[string]any{})); !reflect.DeepEqual(got, []string{"exec", "job"}) {
		t.Fatalf("managed token tools/list=%v", got)
	}
}

func TestConnectionToolListRollbackRestoresEarlierRevision(t *testing.T) {
	s, _ := connectionToolListHub(t)
	// A revision written by an older Hub does not know the key at all.
	s.mu.Lock()
	s.settingsHistory = []settingsRevision{{Revision: 1, Values: map[string]any{"stale_mcp_retention_days": 30}}}
	s.settingsRevision = 1
	s.mu.Unlock()
	if result, status := setConnectionToolLists(t, s, map[string]any{shortListConnection: []any{"exec"}}); status != http.StatusOK {
		t.Fatalf("enable status=%d %v", status, result)
	}
	if result, status := s.callHubTool("settings_rollback", map[string]any{"revision": int64(1), "expected_revision": int64(2)}); status != http.StatusOK {
		t.Fatalf("rollback status=%d %v", status, result)
	}
	if got := listedToolNames(connectionToolListRPC(t, s, shortListConnection, "tools/list", map[string]any{})); !slices.Contains(got, "search") {
		t.Fatalf("rollback kept the short list: %v", got)
	}
}

func TestConnectionToolListRejectsInvalidInput(t *testing.T) {
	s, _ := connectionToolListHub(t)
	for name, lists := range map[string]any{
		"not a map":           "exec",
		"empty connection":    map[string]any{"": []any{"exec"}},
		"spaced connection":   map[string]any{"a b": []any{"exec"}},
		"not a list":          map[string]any{"a": "exec"},
		"empty list":          map[string]any{"a": []any{}},
		"unknown tool":        map[string]any{"a": []any{"exec", "shell_exec"}},
		"non-string tool":     map[string]any{"a": []any{"exec", 1}},
		"duplicate tool":      map[string]any{"a": []any{"exec", "exec"}},
		"no code entry point": map[string]any{"a": []any{"discover", "schema", "job"}},
	} {
		if _, err := validateHubSettingValue("connection_tool_lists", lists); err == nil {
			t.Errorf("%s: accepted %v", name, lists)
		}
	}
	if _, status := s.callHubTool("settings_set", map[string]any{"settings": map[string]any{"connection_tool_lists": map[string]any{"a": []any{"exec"}}}}); status != http.StatusConflict {
		t.Errorf("write without expected_revision status=%d", status)
	}
}

// An id that no connection uses would be stored and never take effect, so the
// write is refused and says where the right id is.
func TestConnectionToolListRefusesAnIDThatNoConnectionUses(t *testing.T) {
	s, _ := connectionToolListHub(t)
	_, named, err := s.issueManagedMCPToken("named", 7, s.cfg.PublicOrigin, s.cfg.PublicOrigin)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.managedMCP["refresh-row"] = managedMCPToken{ID: "refresh-row", ClientID: shortListConnection, TokenKind: "oauth_refresh"}
	s.mu.Unlock()
	for name, id := range map[string]string{"unknown": "nobody", "client id of a named token": named.ClientID, "OAuth refresh row": "refresh-row"} {
		result, status := setConnectionToolLists(t, s, map[string]any{id: []any{"exec"}})
		if message := firstString(result, "error"); status != http.StatusBadRequest || !strings.Contains(message, id) || !strings.Contains(message, "access_clients") {
			t.Errorf("%s: status=%d %v", name, status, result)
		}
	}

	// A list whose connection is gone must not block later writes.
	if result, status := setConnectionToolLists(t, s, map[string]any{shortListConnection: []any{"exec"}}); status != http.StatusOK {
		t.Fatalf("enable status=%d %v", status, result)
	}
	s.mu.Lock()
	delete(s.oauthClients, shortListConnection)
	s.mu.Unlock()
	if result, status := setConnectionToolLists(t, s, map[string]any{shortListConnection: []any{"exec"}, fullListConnection: []any{"exec"}}); status != http.StatusOK {
		t.Fatalf("write beside a stale list status=%d %v", status, result)
	}
}

// Every sign-in of one app creates a new connection id. A list set for the app
// itself must reach each of them, and a list of one connection wins over it.
func TestConnectionToolListOfAnAppSurvivesANewSignIn(t *testing.T) {
	s, _ := connectionToolListHub(t)
	signIn := func(id string) []string {
		t.Helper()
		s.mu.Lock()
		s.oauthClients[id] = oauthClientMetadata{Role: "owner", CreatedAt: time.Now().Unix(), RegistrationID: shortListConnection}
		err := s.saveOAuthClientsStateLocked()
		s.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		token, err := s.issueOAuthConnectionToken(managedMCPToken{ClientID: shortListConnection, OAuthBindingID: id, Audience: "https://hub.example", Scope: "gptadmin.read gptadmin.exec"})
		if err != nil {
			t.Fatal(err)
		}
		return listedToolNames(bearerToolListRPC(t, s, token, "tools/list", map[string]any{}))
	}
	if got := signIn("oauth-connection-first"); !slices.Contains(got, "search") {
		t.Fatalf("app must start with the full list: %v", got)
	}
	lists := map[string]any{shortListConnection: []any{"discover", "schema", "exec", "job"}, "oauth-connection-first": []any{"exec"}}
	if result, status := setConnectionToolLists(t, s, lists); status != http.StatusOK {
		t.Fatalf("enable status=%d %v", status, result)
	}
	if got := signIn("oauth-connection-second"); !reflect.DeepEqual(got, shortToolList) {
		t.Errorf("new sign-in tools/list=%v want %v", got, shortToolList)
	}
	if got := signIn("oauth-connection-first"); !reflect.DeepEqual(got, []string{"exec"}) {
		t.Errorf("the list of one connection must win: %v", got)
	}
}

func TestSelectConnectionToolList(t *testing.T) {
	lists := map[string]any{"sign-in": []any{"exec"}, "app": []any{"ro", "job"}, "empty": []any{}}
	for name, test := range map[string]struct {
		lists                    map[string]any
		connection, registration string
		want                     []string
	}{
		"the connection wins over its app": {lists, "sign-in", "app", []string{"exec"}},
		"the app covers a new sign-in":     {lists, "new", "app", []string{"ro", "job"}},
		"an empty list falls back":         {lists, "empty", "app", []string{"ro", "job"}},
		"neither is listed":                {lists, "new", "other", nil},
		"no registration":                  {lists, "new", "", nil},
		"no setting":                       {nil, "sign-in", "app", nil},
	} {
		if got := selectConnectionToolList(test.lists, test.connection, test.registration); !slices.Equal(got, test.want) {
			t.Errorf("%s: got %v, want %v", name, got, test.want)
		}
	}
}

func TestFirstUnknownConnection(t *testing.T) {
	entry := func(ids ...string) map[string]any {
		lists := map[string]any{}
		for _, id := range ids {
			lists[id] = []any{"exec"}
		}
		return lists
	}
	for name, test := range map[string]struct {
		requested, stored map[string]any
		usable            map[string]bool
		want              string
		unknown           bool
	}{
		"nothing requested":          {entry(), entry(), nil, "", false},
		"usable id":                  {entry("a"), entry(), map[string]bool{"a": true}, "", false},
		"stored id stays writable":   {entry("gone"), entry("gone"), map[string]bool{"gone": false}, "", false},
		"first unknown in id order":  {entry("c", "b", "a"), entry(), map[string]bool{"a": true}, "b", true},
		"missing observation counts": {entry("a"), nil, nil, "a", true},
	} {
		if got, unknown := firstUnknownConnection(test.requested, test.stored, test.usable); got != test.want || unknown != test.unknown {
			t.Errorf("%s: got %q %v, want %q %v", name, got, unknown, test.want, test.unknown)
		}
	}
}
