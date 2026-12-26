package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	browserSecretValue = "synthetic-browser-secret-value"
	browserTestChild   = "mcp:shell:member-a:bezbrowser"
)

// browserSecretNodes is a writer with the vault and a member without it whose
// caller may use the browser of the member and one other child.
func browserSecretNodes(t *testing.T) (*Server, *Server, *http.Request) {
	t.Helper()
	writer, member, token, _ := bearerAdmissionNodes(t)
	allowBrowserTools(t, writer, member, []string{"browser_login", "browser_type", "browser_evaluate", "open", "shell_exec", "exec"})
	caller := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
	caller.Header.Set("Authorization", "Bearer "+token)
	if !member.mcpAuth(httptest.NewRecorder(), caller) {
		t.Fatal("member rejected caller")
	}
	member.mu.Lock()
	for id, ref := range map[string]string{browserTestChild: "bezbrowser", "mcp:shell:member-a:notes": "notes"} {
		member.agents[id] = &Agent{AgentID: id, Name: ref, Kind: "child_mcp", Status: "online", LastSeen: float64(member.now().Unix()),
			Meta: map[string]any{"approved": true, "enabled": true, "parent_server_id": "shell:member-a", "child_ref": ref}}
	}
	member.mu.Unlock()
	owner := secretOwnerFingerprint(caller)
	createMarkSecretForTest(t, writer, owner, "router-admin", []string{"router.example"}, browserSecretValue)
	createMarkSecretForTest(t, writer, owner, "no-site", nil, "synthetic-no-site-value")
	createMarkSecretForTest(t, writer, "claim:foreign", "foreign", []string{"router.example"}, "synthetic-foreign-value")
	member.executeMCPTool(caller, "shell:member-a", "shell_exec", map[string]any{"cmd": "true"}, true, time.Second, "")
	return writer, member, caller
}

func allowBrowserTools(t *testing.T, writer, member *Server, tools []string) {
	t.Helper()
	if _, err := writer.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profile := profiles["fixture"]
		profile.AllowedTargets = []string{"hub", "shell:member-a", browserTestChild, "mcp:shell:member-a:notes"}
		profile.AllowedTools = tools
		profile.Version++
		profiles["fixture"] = profile
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := membershipHTTP(writer, "POST", "/admin/api/auth-snapshot/export", "fixture-owner", nil); got.Code != http.StatusOK {
		t.Fatal("profile generation export", got.Code)
	}
	member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, false)
}

// childCallArguments is what the browser of the node receives for a job.
func childCallArguments(t *testing.T, s *Server, result map[string]any) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.shellJobs[firstString(result, "job_id")]
	if job == nil {
		t.Fatalf("not queued: %v", result)
	}
	return mapValue(job.Arguments["arguments"])
}

func TestBrowserOfANodeWithoutTheVaultGetsAPasswordForItsSite(t *testing.T) {
	_, member, caller := browserSecretNodes(t)
	for name, tc := range map[string]struct {
		tool, field string
		args        map[string]any
	}{
		"login":                      {"browser_login", "password", map[string]any{"tabId": 1, "username": "admin", "password": "<secret:router-admin>"}},
		"login, reference":           {"browser_login", "password", map[string]any{"tabId": 1, "password": map[string]any{"$secret": "router-admin"}}},
		"login, mark in a reference": {"browser_login", "password", map[string]any{"tabId": 1, "password": map[string]any{"$secret": "<secret:router-admin>"}}},
		"type":                       {"browser_type", "text", map[string]any{"tabId": 1, "selector": "#p", "text": "<secret:router-admin>"}},
		"caller's own site list is replaced": {"browser_type", "text", map[string]any{"tabId": 1, "selector": "#p", "text": "<secret:router-admin>",
			"expectedHosts": []any{"other.example"}}},
	} {
		t.Run(name, func(t *testing.T) {
			result, _ := member.executeMCPTool(caller, browserTestChild, tc.tool, tc.args, true, time.Second, "")
			sent := childCallArguments(t, member, result)
			if sent[tc.field] != browserSecretValue {
				t.Errorf("%s was not filled in", tc.field)
			}
			if hosts, _ := json.Marshal(sent["expectedHosts"]); string(hosts) != `["router.example"]` {
				t.Errorf("expectedHosts = %s", hosts)
			}
			if shown, _ := json.Marshal(result); strings.Contains(string(shown), browserSecretValue) {
				t.Error("the answer carries the value")
			}
		})
	}
}

// The page can be read back by a later call that carries no secret, and this
// node cannot find the value in its own vault.
func TestAPasswordTypedInTheBrowserIsMaskedInLaterOutput(t *testing.T) {
	_, member, caller := browserSecretNodes(t)
	page := func() string {
		data, _ := json.Marshal(member.maskOutput(caller, map[string]any{"value": "field holds " + browserSecretValue}, false))
		return string(data)
	}
	if !strings.Contains(page(), browserSecretValue) {
		t.Fatal("fixture: the member already knows the value")
	}
	member.executeMCPTool(caller, browserTestChild, "browser_login", map[string]any{"tabId": 1, "password": "<secret:router-admin>"}, true, time.Second, "")
	if got := page(); strings.Contains(got, browserSecretValue) || !strings.Contains(got, "hidden") {
		t.Errorf("later output shows %s", got)
	}

	// The tab outlives a restart of the hub, and so does the mask.
	onDisk, err := os.ReadFile(member.typedSecretsFile())
	if err != nil || strings.Contains(string(onDisk), browserSecretValue) {
		t.Fatalf("saved values: %v, readable %v", err, err == nil)
	}
	config := member.cfg
	if err := member.Close(); err != nil {
		t.Fatal(err)
	}
	member = New(config)
	t.Cleanup(func() { _ = member.Close() })
	if got := page(); strings.Contains(got, browserSecretValue) || !strings.Contains(got, "hidden") {
		t.Errorf("output after a restart shows %s", got)
	}
}

func TestBrowserPasswordIsRefusedOutsideItsRule(t *testing.T) {
	_, member, caller := browserSecretNodes(t)
	for name, tc := range map[string]struct {
		target, tool string
		args         map[string]any
		want         string
	}{
		"another child MCP":     {"mcp:shell:member-a:notes", "open", map[string]any{"password": "<secret:router-admin>"}, "is not a saved secret you can use"},
		"same tool elsewhere":   {"mcp:shell:member-a:notes", "browser_login", map[string]any{"password": "<secret:router-admin>"}, "is not a saved secret you can use"},
		"another browser tool":  {browserTestChild, "browser_evaluate", map[string]any{"tabId": 1, "expression": "<secret:router-admin>"}, "is not a saved secret you can use"},
		"another field":         {browserTestChild, "browser_login", map[string]any{"tabId": 1, "username": "<secret:router-admin>"}, "is not a saved secret you can use"},
		"two fields":            {browserTestChild, "browser_login", map[string]any{"tabId": 1, "username": "<secret:router-admin>", "password": "<secret:router-admin>"}, "is not a saved secret you can use"},
		"secret without a site": {browserTestChild, "browser_login", map[string]any{"tabId": 1, "password": "<secret:no-site>"}, "no site"},
		"foreign secret":        {browserTestChild, "browser_login", map[string]any{"tabId": 1, "password": "<secret:foreign>"}, "is not a saved secret you can use"},
		"unknown secret":        {browserTestChild, "browser_login", map[string]any{"tabId": 1, "password": "<secret:nothing>"}, "is not a saved secret you can use"},
	} {
		result, status := member.executeMCPTool(caller, tc.target, tc.tool, tc.args, true, time.Second, "")
		if status != http.StatusForbidden || !strings.Contains(firstString(result, "error"), tc.want) || result["job_id"] != nil {
			t.Errorf("%s: status %d, %v", name, status, result)
		}
	}
}

// The writer checks everything itself: a node is not trusted to ask only for
// what its caller may do.
func TestWriterRefusesABrowserSecretRequestOutsideTheRule(t *testing.T) {
	writer, member, caller := browserSecretNodes(t)
	token := strings.TrimPrefix(caller.Header.Get("Authorization"), "Bearer ")
	good := func() nodeSecretResolveRequest {
		return nodeSecretResolveRequest{Token: token, Target: "shell:member-a", Ref: "router-admin", Child: browserTestChild, Tool: "browser_login",
			Args: map[string]any{"password": map[string]any{"$secret": "router-admin"}}}
	}
	ask := func(input nodeSecretResolveRequest) (int, string) {
		body, _ := json.Marshal(input)
		request := httptest.NewRequest(http.MethodPost, nodeSecretResolvePath, strings.NewReader(string(body)))
		request.Header.Set("Authorization", "Bearer "+member.nodeIdentity.NodeKey)
		server := httptest.NewServer(writer.Handler())
		defer server.Close()
		request.URL.Scheme, request.URL.Host, request.RequestURI = "http", strings.TrimPrefix(server.URL, "http://"), ""
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var output map[string]any
		_ = json.NewDecoder(response.Body).Decode(&output)
		return response.StatusCode, firstString(output, "value")
	}
	if status, value := ask(good()); status != http.StatusOK || value != browserSecretValue {
		t.Fatalf("own browser: status %d", status)
	}
	for name, change := range map[string]func(*nodeSecretResolveRequest){
		"browser of another node": func(i *nodeSecretResolveRequest) { i.Child = "mcp:shell:other:bezbrowser" },
		"another child":           func(i *nodeSecretResolveRequest) { i.Child = "mcp:shell:member-a:notes" },
		"another tool":            func(i *nodeSecretResolveRequest) { i.Tool = "browser_evaluate" },
		"tool without a child":    func(i *nodeSecretResolveRequest) { i.Child = "" },
		"another reference":       func(i *nodeSecretResolveRequest) { i.Ref = "no-site" },
		"secret without a site": func(i *nodeSecretResolveRequest) {
			i.Ref, i.Args = "no-site", map[string]any{"password": map[string]any{"$secret": "no-site"}}
		},
		"foreign caller": func(i *nodeSecretResolveRequest) { i.Token += "x" },
	} {
		input := good()
		change(&input)
		if status, value := ask(input); status == http.StatusOK || value != "" {
			t.Errorf("%s: status %d, value given %v", name, status, value != "")
		}
	}
	allowBrowserTools(t, writer, member, []string{"shell_exec"})
	if status, value := ask(good()); status != http.StatusForbidden || value != "" {
		t.Errorf("caller without the browser tool: status %d", status)
	}
}

func TestBrowserSecretKey(t *testing.T) {
	placeholder := map[string]any{"$secret": "k"}
	for name, tc := range map[string]struct {
		tool string
		args map[string]any
		want string
	}{
		"login password":     {"browser_login", map[string]any{"password": placeholder}, "k"},
		"typed text":         {"browser_type", map[string]any{"text": placeholder}, "k"},
		"mark as reference":  {"browser_type", map[string]any{"text": map[string]any{"$secret": "<secret:k>"}}, "k"},
		"with a prefix":      {"browser_type", map[string]any{"text": map[string]any{"$secret": "k", "prefix": "Bearer "}}, ""},
		"plain text":         {"browser_type", map[string]any{"text": "k"}, ""},
		"another field":      {"browser_login", map[string]any{"username": placeholder}, ""},
		"another tool":       {"browser_evaluate", map[string]any{"text": placeholder}, ""},
		"no arguments":       {"browser_login", nil, ""},
		"not a string value": {"browser_login", map[string]any{"password": map[string]any{"$secret": 1}}, ""},
	} {
		if _, got := browserSecretKey(tc.tool, tc.args); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A password this node could not hide later is not typed at all.
func TestAPasswordIsNotTypedWhenItsMaskCannotBeKept(t *testing.T) {
	for name, breakIt := range map[string]func(t *testing.T, member *Server) *Server{
		"the file cannot be written": func(t *testing.T, member *Server) *Server {
			if err := os.MkdirAll(filepath.Join(member.typedSecretsFile(), "in-the-way"), 0o700); err != nil {
				t.Fatal(err)
			}
			return member
		},
		"the saved file is damaged": func(t *testing.T, member *Server) *Server {
			if err := os.WriteFile(member.typedSecretsFile(), []byte("damaged"), 0o600); err != nil {
				t.Fatal(err)
			}
			if member.typedSecrets.unreadable = member.loadTypedSecrets(); member.typedSecrets.unreadable == nil {
				t.Fatal("fixture: the damaged file was read")
			}
			return member
		},
		"the memory is full": func(t *testing.T, member *Server) *Server {
			for i := range typedSecretLimit {
				member.typedSecrets.remember(fmt.Sprint("value-", i))
			}
			return member
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, member, caller := browserSecretNodes(t)
			member = breakIt(t, member)
			result, status := member.executeMCPTool(caller, browserTestChild, "browser_login", map[string]any{"tabId": 1, "password": "<secret:router-admin>"}, true, time.Second, "")
			shown, _ := json.Marshal(result)
			if status != http.StatusForbidden || result["job_id"] != nil || !strings.Contains(string(shown), "was not typed") {
				t.Errorf("status %d, answer %s", status, shown)
			}
			if strings.Contains(string(shown), browserSecretValue) {
				t.Error("the answer carries the value")
			}
		})
	}
}

func TestTypedSecretMemory(t *testing.T) {
	var memory typedSecrets
	for _, value := range []string{"first", "", "second", "first"} {
		if !memory.remember(value) {
			t.Errorf("%q was not kept", value)
		}
	}
	if got := memory.values(); !reflect.DeepEqual(got, []string{"first", "second"}) {
		t.Errorf("values = %q", got)
	}
	for i := range typedSecretLimit - 2 {
		if !memory.remember(fmt.Sprint("value-", i)) {
			t.Fatalf("value %d was not kept", i)
		}
	}
	if memory.remember("one too many") || !memory.remember("second") {
		t.Error("a full memory must refuse a new value and still know the old ones")
	}
	if got := memory.values(); len(got) != typedSecretLimit || !slices.Contains(got, "first") {
		t.Errorf("%d values kept", len(got))
	}
}

// browserPage stands for bezbrowser on the node: it types only on an expected
// host and lets a later call read the page.
type browserPage struct{ host, field string }

func (p *browserPage) call(tool string, args map[string]any) map[string]any {
	text := func(value string, failed bool) map[string]any {
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": value}}, "isError": failed}
	}
	if tool == "browser_evaluate" {
		return text("field holds "+p.field, false)
	}
	if hosts := sliceValue(args["expectedHosts"]); len(hosts) != 1 || hosts[0] != p.host {
		return text("SITE_MISMATCH", true)
	}
	p.field = firstString(args, "password")
	return text("typed", false)
}

// The whole way of a client: MCP over HTTP to the node, its browser, and back.
func TestClientSignsInThroughTheBrowserOfTheNode(t *testing.T) {
	_, member, caller := browserSecretNodes(t)
	token := strings.TrimPrefix(caller.Header.Get("Authorization"), "Bearer ")
	page := &browserPage{}
	member.mu.Lock()
	identity, executorToken := member.localExecutors["shell:member-a"], member.localExecutorTokens["shell:member-a"]
	member.mu.Unlock()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if query := r.URL.Query(); query.Has("server_id") { // the shared executor fixture polls under its own identity
			for key, value := range identity {
				query.Set(key, value)
			}
			r.URL.RawQuery = query.Encode()
		}
		member.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(hub.Close)
	executor := &codeModeShellAgent{name: "member-a", token: executorToken, base: hub.URL, stop: make(chan struct{}), done: make(chan struct{}),
		handler: func(tool string, args map[string]any) (any, error) {
			if tool != "mcp_call" {
				return nil, errors.New("unexpected tool " + tool)
			}
			return page.call(firstString(args, "name"), mapValue(args["arguments"])), nil
		}}
	go executor.run()
	t.Cleanup(executor.close)
	send := func(tool string, args map[string]any) string {
		w := oauthInventoryRequest(t, member, http.MethodPost, "/mcp", token, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "exec", "arguments": map[string]any{"call": map[string]any{"target": browserTestChild, "tool": tool, "args": args}}}})
		if strings.Contains(w.Body.String(), browserSecretValue) {
			t.Errorf("%s: the client sees the password", tool)
		}
		return w.Body.String()
	}
	signIn := map[string]any{"tabId": 1, "password": "<secret:router-admin>"}
	send("browser_evaluate", map[string]any{"tabId": 1, "expression": "1"}) // the first call may only bring instructions

	page.host = "other.example"
	if got := send("browser_login", signIn); !strings.Contains(got, "SITE_MISMATCH") || page.field != "" {
		t.Errorf("another site: %s", got)
	}
	page.host = "router.example"
	if got := send("browser_login", signIn); !strings.Contains(got, "typed") || page.field != browserSecretValue {
		t.Errorf("own site: %s", got)
	}
	if got := send("browser_evaluate", map[string]any{"tabId": 1, "expression": "document.querySelector('#p').value"}); !strings.Contains(got, "field holds") || !strings.Contains(got, "secret:hidden") {
		t.Errorf("read back: %s", got)
	}
}
