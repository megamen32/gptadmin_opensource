package hub

import (
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestContextHintNormalizationAndResolution(t *testing.T) {
	tests := []struct {
		name  string
		input contextHintInput
		event string
		ok    bool
	}{
		{name: "forbidden", input: contextHintInput{OuterCode: "forbidden"}, event: "authorization_denied", ok: true},
		{name: "unauthorized", input: contextHintInput{HTTPStatus: 401}, event: "authorization_denied", ok: true},
		{name: "offline queue", input: contextHintInput{OuterCode: "nonterminal", AgentStatus: "offline"}, event: "executor_unreachable", ok: true},
		{name: "unknown outcome", input: contextHintInput{OuterCode: "task_outcome_unknown"}, event: "operation_outcome_unknown", ok: true},
		{name: "unknown outcome on offline executor", input: contextHintInput{OuterCode: "failed", InnerCode: "task_outcome_unknown", AgentStatus: "offline", OS: "darwin", Tool: "shell_exec"}, event: "operation_outcome_unknown", ok: true},
		{name: "timed out shell", input: contextHintInput{Tool: "shell_exec", TimedOut: true}, event: "command_timeout", ok: true},
		{name: "unknown", input: contextHintInput{OuterCode: "failed"}, ok: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			event, ok := normalizeHintEvent(test.input)
			if event != test.event || ok != test.ok {
				t.Fatalf("normalizeHintEvent=%q,%v want %q,%v", event, ok, test.event, test.ok)
			}
		})
	}

	plugins := embeddedContextPluginList()
	if len(plugins) != 2 {
		t.Fatalf("embedded plugins=%d, want 2", len(plugins))
	}
	cases := []struct {
		name     string
		event    string
		facts    contextHintFacts
		wantID   string
		disabled map[string]bool
	}{
		{name: "darwin unreachable", event: "executor_unreachable", facts: contextHintFacts{OS: "darwin arm64"}, wantID: "macos-approval/recover"},
		{name: "linux unreachable", event: "executor_unreachable", facts: contextHintFacts{OS: "linux"}},
		{name: "forbidden", event: "authorization_denied", facts: contextHintFacts{OS: "darwin"}},
		{name: "unknown operation outcome", event: "operation_outcome_unknown", facts: contextHintFacts{OS: "darwin", Tool: "shell_exec"}},
		{name: "disabled", event: "executor_unreachable", facts: contextHintFacts{OS: "darwin"}, disabled: map[string]bool{"macos-approval": true}},
		{name: "find timeout", event: "command_timeout", facts: contextHintFacts{Tool: "shell_exec", Cmd: "find /tmp -type f"}, wantID: "fleet-search/rg"},
		{name: "grep success is not a timeout", event: "", facts: contextHintFacts{Tool: "shell_exec", Cmd: "grep foo file"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got := resolveHints(test.event, test.facts, plugins, test.disabled)
			if test.wantID == "" {
				if len(got) != 0 {
					t.Fatalf("resolveHints=%v, want no hints", got)
				}
				return
			}
			if len(got) != 1 || got[0].ID != test.wantID {
				t.Fatalf("resolveHints=%v, want %s", got, test.wantID)
			}
		})
	}
}

func TestContextPluginEmbeddedFilesMatchCanonical(t *testing.T) {
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller unavailable")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../../.."))
	canonicalRoots := map[string]string{
		"macos/approval": filepath.Join(root, "extras/os/macos/approval"),
		"fleet-search":   filepath.Join(root, "plugins/gptadmin-context/fleet-search"),
	}

	for embeddedRoot, canonicalRoot := range canonicalRoots {
		expected := map[string]string{}
		err := filepath.WalkDir(canonicalRoot, func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(canonicalRoot, name)
			if err != nil {
				return err
			}
			if rel != "plugin.json" && rel != "gptadmin-context.json" && filepath.Base(rel) != "SKILL.md" {
				return nil
			}
			data, err := os.ReadFile(name)
			expected[filepath.ToSlash(rel)] = string(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		actual := map[string]string{}
		prefix := "context_plugins/" + embeddedRoot + "/"
		err = fs.WalkDir(contextPluginFiles, strings.TrimSuffix(prefix, "/"), func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			data, err := fs.ReadFile(contextPluginFiles, name)
			actual[strings.TrimPrefix(name, prefix)] = string(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(actual) != len(expected) {
			t.Fatalf("embedded file set drift for %s: got %d files, want %d", embeddedRoot, len(actual), len(expected))
		}
		for name, want := range expected {
			if got, ok := actual[name]; !ok || got != want {
				t.Errorf("embedded drift for %s/%s", embeddedRoot, name)
			}
		}
	}
}

func TestContextPluginSkillResourceIsNotListed(t *testing.T) {
	uri := contextHintSkillURI("fleet-search", "filesystem-search")
	if !isContextPluginResourceURI(uri) {
		t.Fatal("skill URI was not recognized")
	}
	if _, _, ok := contextPluginResource(uri); !ok {
		t.Fatal("embedded skill was not found")
	}
	if strings.Contains(uri, " ") {
		t.Fatalf("invalid skill URI %q", uri)
	}
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	r := requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil), map[string]any{
		"sub": "context-resource-test", "client_id": "context-resource-test", "scope": "gptadmin.read", "access_mode": accessModeFull,
	})
	resources := s.appsSDKResourcesListForRequest(r)
	listed := contextHintMaps(resources["resources"])
	if len(listed) == 0 {
		t.Fatal("resource-list check did not inspect the known schema resources")
	}
	for _, resource := range listed {
		if firstString(resource, "uri") == uri {
			t.Fatal("context skill was listed instead of being read on demand")
		}
	}
	read := s.appsSDKResourceRead(r, uri)
	contents := contextHintMaps(read["contents"])
	if len(contents) != 1 || firstString(contents[0], "text") == "" {
		t.Fatalf("skill resource read=%v", read)
	}
	search := s.searchToolsForRequest(r, map[string]any{"query": "recover privileges", "limit": 10})
	items := contextHintMaps(search["results"])
	if len(items) == 0 {
		t.Fatalf("skill search returned no rows: %v", search)
	}
}

func contextHintMaps(value any) []map[string]any {
	if maps, ok := value.([]map[string]any); ok {
		return maps
	}
	var maps []map[string]any
	for _, item := range sliceValue(value) {
		maps = append(maps, mapValue(item))
	}
	return maps
}

func TestContextHintsOfflineDarwinExecAndRepeatSuppression(t *testing.T) {
	host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) { return codeModeShellResult(map[string]any{}), nil })
	host.agent.close()
	host.http.Close() // Wait for in-flight polls before marking the host offline.
	host.server.mu.Lock()
	host.server.agents["shell:fixture"].Meta["os"] = "darwin arm64"
	host.server.agents["shell:fixture"].Status = "offline"
	host.server.agents["shell:fixture"].LastSeen = float64(time.Now().Add(-2 * time.Hour).Unix())
	host.server.mu.Unlock()
	r := codeModeHostRequest(t, host)
	r.Header.Set("Authorization", "Bearer context-hints-test")
	code := `await mcp.call('shell:fixture','shell_exec',{cmd:'id'}); return 1;`
	first, status := codeModeExecRun(t, host, r, code, nil)
	if status == http.StatusOK || firstString(first, "status") != "failed" {
		t.Fatalf("offline Darwin exec unexpectedly succeeded: status=%d response=%v", status, first)
	}
	hints := contextHintMaps(first["hints"])
	if len(hints) != 1 || firstString(hints[0], "id") != "macos-approval/recover" {
		t.Fatalf("offline Darwin hints=%v response=%v", first["hints"], first)
	}
	second, status := codeModeExecRun(t, host, r, code, nil)
	if status == http.StatusOK || len(contextHintMaps(second["hints"])) != 0 {
		t.Fatalf("repeat suppression failed: status=%d response=%v", status, second)
	}
}

func TestContextHintsSuccessLinuxAndTimedOutFind(t *testing.T) {
	linux := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) { return codeModeShellResult(map[string]any{}), nil })
	linux.agent.close()
	linux.http.Close() // Wait for in-flight polls before marking the host offline.
	linux.server.mu.Lock()
	linux.server.agents["shell:fixture"].Meta["os"] = "linux"
	linux.server.agents["shell:fixture"].Status = "offline"
	linux.server.agents["shell:fixture"].LastSeen = float64(time.Now().Add(-2 * time.Hour).Unix())
	linux.server.mu.Unlock()
	linuxRequest := codeModeHostRequest(t, linux)
	linuxRequest.Header.Set("Authorization", "Bearer linux-context-hints-test")
	linuxFailure, _ := codeModeExecRun(t, linux, linuxRequest, `await mcp.call('shell:fixture','shell_exec',{cmd:'id'}); return 1;`, nil)
	if len(contextHintMaps(linuxFailure["hints"])) != 0 {
		t.Fatalf("Linux target received approval hint: %v", linuxFailure["hints"])
	}

	timedOut := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
		return codeModeShellResult(map[string]any{"timed_out": true, "stdout": ""}), nil
	})
	timedOut.server.mu.Lock()
	timedOut.server.agents["shell:fixture"].Meta["os"] = "linux"
	timedOut.server.mu.Unlock()
	timedRequest := codeModeHostRequest(t, timedOut)
	timedRequest.Header.Set("Authorization", "Bearer timed-out-context-hints-test")
	completed, status := codeModeExecRun(t, timedOut, timedRequest, `return await mcp.call('shell:fixture','shell_exec',{cmd:'find /tmp -type f'});`, nil)
	if status != http.StatusOK || firstString(completed, "status") != "completed" {
		t.Fatalf("timed-out shell call did not complete: status=%d response=%v", status, completed)
	}
	hints := contextHintMaps(completed["hints"])
	if len(hints) != 1 || firstString(hints[0], "id") != "fleet-search/rg" {
		t.Fatalf("timed-out find hints=%v", completed["hints"])
	}

	success, request := codeModeFixture(t)
	defer success.Close()
	result, status := codeModeRun(t, success, request, map[string]any{"code": "return {ok:true};"})
	if status != http.StatusOK || firstString(result, "status") != "completed" {
		t.Fatalf("successful exec failed: status=%d response=%v", status, result)
	}
	if _, exists := result["hints"]; exists {
		t.Fatalf("successful exec unexpectedly included hints: %v", result)
	}
}

func TestContextHintsDisabledSetting(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	s.mu.Lock()
	s.settings.Values["context_hints_disabled"] = "macos-approval"
	s.mu.Unlock()
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer disabled-context-hints-test")
	hints := s.contextHintsForRequest(r, []contextHintInput{{OuterCode: "nonterminal", AgentStatus: "offline", OS: "darwin", Tool: "shell_exec"}})
	if len(hints) != 0 {
		t.Fatalf("disabled plugin still delivered hints: %v", hints)
	}
}

func BenchmarkResolveHintsMiss200Plugins(b *testing.B) {
	plugins := make([]contextPlugin, 200)
	for i := range plugins {
		plugins[i] = contextPlugin{Name: "plugin", Version: "1", Hints: []contextHintRule{{ID: "hint", When: contextHintWhen{Events: []string{"other"}}, Hint: "unused", Skill: "skill"}}}
	}
	facts := contextHintFacts{OS: "linux", Tool: "shell_exec", Cmd: "printf ok"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := resolveHints("command_timeout", facts, plugins, nil); len(got) != 0 {
			b.Fatal(got)
		}
	}
}

func TestContextHintCommandAlias(t *testing.T) {
	if got := contextHintCommand(map[string]any{"command": "find /tmp -type f"}); got != "find /tmp -type f" {
		t.Fatalf("legacy command alias=%q", got)
	}
}

func TestContextHintDoesNotReplaceDiskUsage(t *testing.T) {
	hints := resolveHints("command_timeout", contextHintFacts{Tool: "shell_exec", Cmd: "du -sh /tmp"}, embeddedContextPluginList(), nil)
	if len(hints) != 0 {
		t.Fatalf("disk usage received search advice: %v", hints)
	}
}

func TestContextPluginToolOnlySearchAndRead(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	result, status := codeModeRun(t, s, r, map[string]any{"code": `
const hit=mcp.search({query:"recover privileges",target:"hub"}).items.find(v=>v.skill==="recover-privileges");
if (!hit || !hit.read || !hit.read.tool) throw new Error("missing tool-only reader");
const read=await mcp.call(hit.read.target,hit.read.tool,hit.read.args);
return {path:hit.path,uri:hit.uri,text:read.data.contents[0].text,args:hit.read.args};`})
	if status != http.StatusOK || firstString(result, "status") != "completed" {
		t.Fatalf("tool-only skill reading failed: status=%d result=%v", status, result)
	}
	read := mapValue(result["result"])
	if firstString(read, "path") != `tools["hub"]["expand"]` || !strings.Contains(firstString(read, "text"), "gptadmin-approve") || firstString(read, "uri") == "" {
		t.Fatalf("skill search/read lost its callable path or content: %v", read)
	}
	other := requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil), map[string]any{"sub": "different-context-reader", "client_id": "different-context-reader", "scope": "gptadmin.read", "access_mode": accessModeFull})
	if firstString(s.expandOperation(other, mapValue(read["args"])), "status") != "failed" {
		t.Fatal("skill read receipt crossed caller identities")
	}
}

func TestContextHintsKeepTimeoutAfterRunFailure(t *testing.T) {
	for _, tail := range []string{`throw new Error('later failure');`, `await mcp.call('shell:fixture','shell_exec',{cmd:'after-timeout'});`} {
		t.Run(tail, func(t *testing.T) {
			host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
				if firstString(args, "cmd") == "after-timeout" {
					return nil, fmt.Errorf("later tool failure")
				}
				return codeModeShellResult(map[string]any{"timed_out": true, "stdout": ""}), nil
			})
			r := codeModeHostRequest(t, host)
			result, status := codeModeExecRun(t, host, r, `await mcp.call('shell:fixture','shell_exec',{cmd:'find /tmp -type f'});`+tail, nil)
			if status == http.StatusOK || firstString(result, "status") != "failed" {
				t.Fatalf("script failure lost: status=%d result=%v", status, result)
			}
			hints := contextHintMaps(result["hints"])
			if len(hints) != 1 || firstString(hints[0], "id") != "fleet-search/rg" {
				t.Fatalf("prior completed timeout hint lost: %v", result)
			}
			wantCalls := 1
			if strings.HasPrefix(tail, "await") {
				wantCalls = 2
			}
			if host.agent.callCount() != wantCalls {
				t.Fatalf("unexpected executor calls: %d", host.agent.callCount())
			}
		})
	}
}

func TestContextPluginRowsDoNotDisplaceFullToolCatalog(t *testing.T) {
	s, child := childSchemaFixture(t, t.TempDir())
	r := requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil), map[string]any{"sub": "context-catalog-budget", "client_id": "context-catalog-budget", "scope": "gptadmin.read gptadmin.exec", "access_mode": accessModeFull})
	cache := s.childSearchCache()
	key := childSearchCacheKey(r, child)
	cache.mu.Lock()
	cache.entries[key] = &childSearchSchemaEntry{childID: child.AgentID, parentID: "shell:fixture", fingerprint: childSearchFingerprint(s, child), loadedAt: time.Now(), tools: []map[string]any{}}
	cache.mu.Unlock()
	baseline := s.searchToolsForRequest(r, map[string]any{"query": "shell_exec"})
	if firstString(baseline, "status") == "failed" {
		t.Fatalf("baseline search failed: %v", baseline)
	}
	index, release, err := s.acquireToolSearchForRequest(r)
	if err != nil {
		t.Fatal(err)
	}
	var ordinary int
	err = index.db.QueryRow("SELECT count(*) FROM tool_search WHERE name NOT LIKE 'context_skill/%'").Scan(&ordinary)
	release()
	if err != nil {
		t.Fatal(err)
	}
	definitions := make([]map[string]any, toolSearchCatalogRowLimit-ordinary)
	for i := range definitions {
		definitions[i] = map[string]any{"name": fmt.Sprintf("capacity_tool_%d", i), "description": "catalog capacity probe", "inputSchema": map[string]any{"type": "object"}}
	}
	cache.mu.Lock()
	cache.entries[key].tools = definitions
	cache.mu.Unlock()
	result := s.searchToolsForRequest(r, map[string]any{"query": "capacity_tool_0"})
	if firstString(result, "status") == "failed" || len(contextHintMaps(result["results"])) == 0 {
		t.Fatalf("optional skill rows displaced ordinary tool discovery: %v", result)
	}
}

func TestContextPluginRowsRespectCatalogByteBudget(t *testing.T) {
	s, child := childSchemaFixture(t, t.TempDir())
	r := requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil), map[string]any{
		"sub": "context-byte-budget", "client_id": "context-byte-budget", "scope": "gptadmin.read gptadmin.exec", "access_mode": accessModeFull,
	})
	r = requestWithAccessProfile(r, AccessProfile{ID: "context-byte-budget", AccessMode: accessModeFull, AllowedTargets: []string{"*"}, AllowedTools: []string{"search", "expand", "capacity_byte_probe"}})
	definitions := []map[string]any{{"name": "capacity_byte_probe", "description": "catalog byte capacity", "inputSchema": map[string]any{"type": "object"}}}
	cache := s.childSearchCache()
	key := childSearchCacheKey(r, child)
	cache.mu.Lock()
	cache.entries[key] = &childSearchSchemaEntry{childID: child.AgentID, parentID: "shell:fixture", fingerprint: childSearchFingerprint(s, child), loadedAt: time.Now(), tools: definitions}
	cache.mu.Unlock()
	baseline := s.searchToolsForRequest(r, map[string]any{"query": "capacity_byte_probe"})
	if firstString(baseline, "status") == "failed" || len(contextHintMaps(baseline["results"])) == 0 {
		t.Fatalf("baseline search failed: %v", baseline)
	}
	index, release, err := s.acquireToolSearchForRequest(r)
	if err != nil {
		t.Fatal(err)
	}
	var ordinaryBytes int64
	err = index.db.QueryRow("SELECT coalesce(sum(length(CAST(target AS BLOB)) + length(CAST(name AS BLOB)) + length(CAST(title AS BLOB)) + length(CAST(description AS BLOB)) + length(CAST(labels AS BLOB)) + length(CAST(settings AS BLOB))), 0) FROM tool_search WHERE name NOT LIKE 'context_skill/%'").Scan(&ordinaryBytes)
	release()
	if err != nil {
		t.Fatal(err)
	}
	padding := int(toolSearchCatalogInputLimit - ordinaryBytes - 100)
	if padding <= 0 {
		t.Fatalf("unexpected baseline catalog size: %d", ordinaryBytes)
	}
	cache.mu.Lock()
	definitions[0]["description"] = firstString(definitions[0], "description") + strings.Repeat("x", padding)
	cache.mu.Unlock()
	result := s.searchToolsForRequest(r, map[string]any{"query": "capacity_byte_probe"})
	if firstString(result, "status") == "failed" || len(contextHintMaps(result["results"])) == 0 {
		t.Fatalf("optional skills exceeded the remaining catalog byte budget: %v", result)
	}
}

func TestContextPluginReadsPreserveExecutionReceipts(t *testing.T) {
	for _, source := range []string{"search", "hint"} {
		t.Run(source, func(t *testing.T) {
			s, r := codeModeFixture(t)
			defer s.Close()
			owner := requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil), map[string]any{
				"sub": "execution-owner", "client_id": "execution-owner", "scope": "gptadmin.read gptadmin.exec", "access_mode": accessModeFull,
			})
			first := ""
			for i := 0; i < operationMaxCount; i++ {
				id := s.rememberOperation(owner, "execute", "hub", map[string]any{"completed_result": i})
				if id == "" {
					t.Fatal("could not seed execution receipt")
				}
				if i == 0 {
					first = id
				}
			}
			var read map[string]any
			if source == "search" {
				result := s.searchToolsForRequest(r, map[string]any{"query": "recover privileges", "target": "hub"})
				for _, hit := range contextHintMaps(result["results"]) {
					if firstString(hit, "skill") == "recover-privileges" {
						read = mapValue(hit["read"])
					}
				}
			} else {
				hints := s.contextHintsForRequest(r, []contextHintInput{{OuterCode: "nonterminal", AgentStatus: "offline", OS: "darwin", Tool: "shell_exec"}})
				if len(hints) == 1 {
					read = mapValue(hints[0]["read"])
				}
			}
			if len(read) == 0 {
				t.Fatal("context skill reader was not offered")
			}
			expanded := s.expandOperation(r, mapValue(read["args"]))
			if firstString(expanded, "status") == "failed" || len(contextHintMaps(mapValue(expanded["data"])["contents"])) != 1 {
				t.Fatalf("context skill could not be read: %v", expanded)
			}
			recovered := s.expandOperation(owner, map[string]any{"id": first})
			if firstString(recovered, "status") == "failed" {
				t.Fatalf("static skill discovery/read evicted another caller's unexpired execution receipt: %v", recovered)
			}
		})
	}
}

func TestContextHintsInstructionGateDoesNotSuggestHostRecovery(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	s.cfg.InstructionContextRequired = true
	s.mu.Lock()
	s.agents["shell:stale-darwin"] = &Agent{AgentID: "shell:stale-darwin", Kind: "virtual_shell", Status: "stale", Meta: map[string]any{"os": "darwin arm64"}}
	s.mu.Unlock()
	bridge := &codeModeBridge{server: s}
	args := map[string]any{"cmd": "id"}
	response, status := bridge.dispatch(r, "shell:stale-darwin", "shell_exec", args, nil, time.Second, "")
	if status != http.StatusPreconditionRequired || response["executed"] != false || firstString(mapValue(response["error"]), "code") != "instructions_required" {
		t.Fatalf("expected a pre-execution instruction refusal: status=%d response=%v", status, response)
	}
	payload := codeModeCallPayload(response, status, "shell:stale-darwin", "shell_exec")
	input := s.contextHintInput("shell:stale-darwin", "shell_exec", args, payload, response, status)
	if hints := s.contextHintsForRequest(r, []contextHintInput{input}); len(hints) != 0 {
		t.Fatalf("a pre-execution instruction gate suggested host recovery: %v", hints)
	}
}
