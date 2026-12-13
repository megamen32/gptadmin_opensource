package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCodeModeInspectJobOwner(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	s.mu.Lock()
	s.relayJobs["relay-owned"] = &relayJob{ID: "relay-owned", AgentID: "demo", Caller: taskCallerFromRequest(r), Status: "completed", CreatedAt: nowFloat(), DoneAt: nowFloat(), Result: map[string]any{"stdout": "relay-owner-marker"}}
	err := s.saveTaskStateLocked("relay-owned")
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	got, status := codeModeRun(t, s, r, map[string]any{"code": `const spec=mcp.inspect('hub','job'); const value=await tools.hub[spec.tool]({id:'relay-owned'}); return JSON.stringify(value).includes('relay-owner-marker')`})
	if status != 200 || got["result"] != true {
		t.Fatalf("owner read: %d %#v", status, got)
	}
	r = requestWithAuthClaims(r, map[string]any{"sub": "foreign", "client_id": "foreign", "scope": "gptadmin.read gptadmin.exec", "access_mode": accessModeFull})
	got, status = codeModeRun(t, s, r, map[string]any{"code": `return await mcp.call('hub','job',{id:'relay-owned'})`})
	raw, _ := json.Marshal(got)
	if status == 200 || strings.Contains(string(raw), "relay-owner-marker") {
		t.Fatalf("owner policy: %d %s", status, raw)
	}
}

func TestCodeModeInspectPublicCatalog(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	for _, name := range publicCatalogNames {
		if name == "exec" || name == "ro" {
			continue
		}
		got, status := codeModeRun(t, s, r, map[string]any{"code": `return mcp.inspect('hub','` + name + `').inputSchema.type`})
		if status != 200 || got["result"] != "object" {
			t.Errorf("%s: %d %#v", name, status, got)
		}
	}
}

func TestCodeModeInspectPrivateRootBeforeLookup(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	s.mu.Lock()
	s.agents["demo"] = &Agent{AgentID: "demo", Name: "Demo", Kind: "remote_mcp", Status: "online", Meta: map[string]any{"enabled": true, "owner_profile_id": "other"}}
	s.mu.Unlock()
	for _, code := range []string{`return mcp.schema('demo')`, `return await tools.demo.hello({})`, `return await mcp.call('hub','schema',{target:'demo'})`} {
		got, status := codeModeRun(t, s, r, map[string]any{"code": code})
		s.mu.Lock()
		jobs := len(s.relayJobs)
		s.mu.Unlock()
		if status == http.StatusOK || jobs != 0 {
			t.Fatalf("%s: %d unauthorized relay jobs, %#v", code, jobs, got)
		}
	}
}

func TestCodeModeInspectRegisteredRoot(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "ctl", RelayAgentToken: "relay", DefaultTimeout: 3 * time.Second, PollMaxTimeout: time.Second})
	defer s.Close()
	registerRelayAgent(t, s, "demo")
	r := requestWithAccessProfile(httptest.NewRequest("POST", "/mcp", nil), AccessProfile{ID: "root", AccessMode: "full", AllowedTargets: []string{"hub", "demo"}, AllowedTools: []string{"exec", "schema", "hello"}})
	r.Header.Set("Authorization", "Bearer ctl")
	done := make(chan map[string]any, 1)
	go func() {
		got, _ := s.callCodeModeTool(r, map[string]any{"code": `const names=mcp.schema('demo').tools; const s=mcp.inspect('demo','hello'); return names.join(',')+':'+s.outputSchema.properties.answer.type;`})
		done <- got
	}()
	for range 2 {
		req := httptest.NewRequest("GET", "/mcp-relay/poll/demo?timeout=1", nil)
		req.Header.Set("Authorization", "Bearer relay")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		var job map[string]any
		if json.Unmarshal(w.Body.Bytes(), &job) != nil || job["method"] != "tools/list" {
			t.Fatalf("schema poll: %s, run: %#v", w.Body.String(), <-done)
		}
		postHubJSON(t, s, "/mcp-relay/result/demo", "relay", `{"id":"`+firstString(job, "id")+`","ok":true,"result":{"tools":[{"name":"hidden","inputSchema":{"type":"object"}},{"name":"hello","inputSchema":{"type":"object"},"outputSchema":{"type":"object","properties":{"answer":{"type":"integer"}}}}]}}`)
	}
	if got := <-done; got["result"] != "hello:integer" {
		t.Fatalf("registered root visibility: %#v", got)
	}
}

func TestCodeModeInspectChildVisibility(t *testing.T) {
	s, child, _ := directSchemaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "completed", "response": map[string]any{"tools": []any{
			map[string]any{"name": "hello", "inputSchema": map[string]any{"type": "object"}, "outputSchema": map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "integer"}}}},
			map[string]any{"name": "hidden", "description": "private-description", "inputSchema": map[string]any{"type": "object"}},
		}}})
	})
	r := httptest.NewRequest("POST", "/mcp", nil)
	r.Header.Set("Authorization", "Bearer schema-test-token")
	r = requestWithAccessProfile(r, AccessProfile{ID: "child", AccessMode: "full", AllowedTargets: []string{"hub", child.AgentID}, AllowedTools: []string{"exec", "schema", "hello"}})
	code := `const t='` + child.AgentID + `'; const names=mcp.schema(t).tools; const s=mcp.inspect(t,names[0],{format:'typescript'}); return [names.join(','),s.outputSchema.properties.answer.type,s.typescript].join(':');`
	got, status := codeModeRun(t, s, r, map[string]any{"code": code})
	if status != 200 || !strings.HasPrefix(firstString(got, "result"), "hello:integer:") || !strings.Contains(firstString(got, "result"), `"answer"?: number`) {
		t.Fatalf("filtered child schema: %d %#v", status, got)
	}
	got, status = codeModeRun(t, s, r, map[string]any{"code": `return mcp.inspect('` + child.AgentID + `','hidden')`})
	if status == http.StatusOK || firstString(mapValue(got["error"]), "code") != "forbidden" {
		t.Fatalf("hidden schema: %d %#v", status, got)
	}
}

func TestSchemaTypeScriptRejectsDuplicateUnion(t *testing.T) {
	if got := schemaTypeScript(map[string]any{"type": []any{"array", "array"}}, 0); got != "unknown" {
		t.Fatalf("invalid union expanded: %s", got)
	}
}

func TestCodeModeInspectOutputSchemaDynamicCall(t *testing.T) {
	s, r := codeModeFixture(t)
	got, status := codeModeRun(t, s, r, map[string]any{"code": `
const exact = await mcp.call('hub','schema',{target:'hub',tool:'resource_receipt'});
const row = exact.response.tools.find(t => t.outputSchema?.properties?.sha256);
const inspected = await mcp.inspect('hub',row.name);
const selected = await mcp.schema('hub',row.name);
if (!inspected.outputSchema?.properties?.sha256 || !selected.outputSchema?.properties?.sha256) throw new Error('missing output schema');
const result = await tools.hub[inspected.tool]({uri:'ui://widget/admin-v3.html'});
return {ok:result.ok, digest:result.sha256.length};`})
	value := mapValue(got["result"])
	if status != http.StatusOK || value["ok"] != true || intFromAny(value["digest"]) != 64 {
		t.Fatalf("dynamic inspect/select/call failed: %d %#v", status, got)
	}
}

func TestCodeModeRejectsRecursiveReadOnlyFacade(t *testing.T) {
	s, r := codeModeFixture(t)
	got, status := codeModeRun(t, s, r, map[string]any{"code": `return await mcp.call('hub','ro',{code:'return 1'});`})
	if status == http.StatusOK || firstString(mapValue(got["error"]), "code") != "recursive_call_denied" {
		t.Fatalf("recursive ro was not denied: %d %#v", status, got)
	}
}

func TestCodeModeInspectTypeScriptOptional(t *testing.T) {
	s, r := codeModeFixture(t)
	got, status := codeModeRun(t, s, r, map[string]any{"code": `
const typed = await mcp.inspect('hub','resource_receipt',{format:'typescript'});
const unknown = await mcp.inspect('hub','status',{format:'typescript'});
return {signature:typed.typescript, fallback:unknown.typescript};`})
	value := mapValue(got["result"])
	if status != http.StatusOK || !strings.Contains(firstString(value, "signature"), `"uri": string`) || !strings.Contains(firstString(value, "fallback"), "unknown") {
		t.Fatalf("TypeScript signatures missing: %d %#v", status, got)
	}
}

func TestCodeModeCallSchemaAsTool(t *testing.T) {
	s, r := codeModeFixture(t)
	got, status := codeModeRun(t, s, r, map[string]any{"code": `const value=await mcp.call('hub','schema',{target:'hub',tool:'status'}); return {status:value.status, hasResponse:!!value.response};`})
	value := mapValue(got["result"])
	if status != http.StatusOK || value["status"] != "completed" || value["hasResponse"] != true {
		t.Fatalf("nested schema unavailable: %d %#v", status, got)
	}
}

func TestCodeModeInspectTypeScriptAfterCachedInspect(t *testing.T) {
	s, r := codeModeFixture(t)
	got, status := codeModeRun(t, s, r, map[string]any{"code": `await mcp.inspect('hub','resource_receipt'); const x=await mcp.inspect('hub','resource_receipt',{format:'typescript'}); return x.typescript;`})
	if status != http.StatusOK || !strings.Contains(firstString(got, "result"), "Promise<") || len(outputRows(got["tool_calls"])) != 1 {
		t.Fatalf("cached inspect lost signature: %d %#v", status, got)
	}
}

func TestSchemaTypeScriptPreservesOptionalAndUnsupported(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"must": map[string]any{"type": "string"}, "maybe": map[string]any{"type": []any{"string", "null"}}, "complex": map[string]any{"oneOf": []any{map[string]any{"type": "string"}}}}, "required": []any{"must"}}
	got := schemaTypeScript(schema, 0)
	if !strings.Contains(got, `"must": string`) || !strings.Contains(got, `"maybe"?: string | null`) || !strings.Contains(got, `"complex"?: unknown`) {
		t.Fatalf("unsafe or inaccurate signature: %s", got)
	}
}

func TestCodeModeTypeScriptSizeActualTool(t *testing.T) {
	s, r := codeModeFixture(t)
	got, status := codeModeRun(t, s, r, map[string]any{"code": `const x=await mcp.inspect('hub','resource_receipt',{format:'typescript'}); return {input:x.inputSchema, output:x.outputSchema, ts:x.typescript};`})
	value := mapValue(got["result"])
	if status != http.StatusOK {
		t.Fatalf("inspect: %d %#v", status, got)
	}
	raw, err := json.Marshal(map[string]any{"inputSchema": value["input"], "outputSchema": value["output"]})
	if err != nil {
		t.Fatal(err)
	}
	ts := firstString(value, "ts")
	t.Logf("resource_receipt schema JSON=%d bytes, TypeScript=%d bytes", len(raw), len(ts))
	t.Logf("signature: %s", ts)
	if len(ts) == 0 {
		t.Fatal("signature missing")
	}
}

func TestCodeModeInspectOneToolAndReuseWithinRun(t *testing.T) {
	s, r := codeModeFixture(t)
	got, status := codeModeRun(t, s, r, map[string]any{"code": `
const first=await mcp.inspect('hub','status');
first.description='caller mutation';
const second=await mcp.inspect('hub','status');
const value=await call('hub','status',{});
return {tool:second.tool, schema:typeof second.inputSchema, catalog:('tools' in second), mutated:second.description==='caller mutation', ok:value.ok};`})
	if status != http.StatusOK {
		t.Fatalf("inspect failed: %d %#v", status, got)
	}
	value := mapValue(got["result"])
	if value["tool"] != "status" || value["schema"] != "object" || value["catalog"] != false || value["mutated"] != false || value["ok"] != true {
		t.Fatalf("inspect returned unrelated catalog or mutable schema: %#v", got)
	}
	reads := 0
	for _, item := range outputRows(got["tool_calls"]) {
		if firstString(mapValue(item), "name") == "schema" {
			reads++
		}
	}
	if reads != 1 {
		t.Fatalf("repeated inspect fetched %d catalogs, want one: %#v", reads, got)
	}
}

func TestCodeModeInspectRequiresExactVisibleTool(t *testing.T) {
	for _, code := range []string{`return mcp.inspect('hub');`, `return mcp.inspect('hub','does_not_exist');`} {
		s, r := codeModeFixture(t)
		got, status := codeModeRun(t, s, r, map[string]any{"code": code})
		if status == http.StatusOK {
			t.Fatalf("invalid inspect returned a catalog: %#v", got)
		}
	}
}

func TestCodeModeInspectPreservesTargetPolicy(t *testing.T) {
	s, r := codeModeFixture(t)
	r = requestWithAccessProfile(r, AccessProfile{ID: "inspect-denied", AccessMode: "full", AllowedTargets: []string{"shell:elsewhere"}})
	got, status := codeModeRun(t, s, r, map[string]any{"code": `return mcp.inspect('hub','status');`})
	if status == http.StatusOK {
		t.Fatalf("inspect bypassed target policy: %#v", got)
	}
}

func TestCodeModeInspectPreservesToolPolicy(t *testing.T) {
	s, r := codeModeFixture(t)
	r = requestWithAccessProfile(r, AccessProfile{ID: "inspect-tool-denied", AccessMode: "full", AllowedTargets: []string{"hub"}, AllowedTools: []string{"exec", "schema", "handover_status"}})
	got, status := codeModeRun(t, s, r, map[string]any{"code": `return mcp.inspect('hub','status');`})
	if status == http.StatusOK {
		t.Fatalf("inspect bypassed tool policy: %#v", got)
	}
}

func TestCodeModeInspectRetainsOptionalContract(t *testing.T) {
	s, r := codeModeFixture(t)
	s.cfg.SchemaContractValidation = true
	got, status := codeModeRun(t, s, r, map[string]any{"code": `const s=mcp.inspect('hub','status');return {version:s.schema_version,digest:s.schema_digest_sha256,tool:s.tool};`})
	value := mapValue(got["result"])
	if status != http.StatusOK || firstString(value, "version") != schemaContractVersion || len(firstString(value, "digest")) != 64 || value["tool"] != "status" {
		t.Fatalf("inspect lost contract identity: %d %#v", status, got)
	}
}

func TestCodeModeInspectRechecksRevokedGrantWithinRun(t *testing.T) {
	for _, method := range []string{"inspect", "schema", "call", "search", "discover", "job", "expand", "tools"} {
		t.Run(method, func(t *testing.T) { checkCodeModeRevocation(t, method) })
	}
}

func checkCodeModeRevocation(t *testing.T, method string) {
	var host *codeModeShellHost
	host = startCodeModeShellHost(t, func(_ string, _ map[string]any) (any, error) {
		_, err := host.server.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
			p := profiles["inspect-revoked"]
			p.AllowedTools = []string{"exec", "schema", "system_inspect"}
			p.Version++
			profiles[p.ID] = p
			return nil
		})
		return codeModeShellResult(map[string]any{"stdout": "revoked", "returncode": 0}), err
	})
	s := host.server
	_, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profiles["inspect-revoked"] = AccessProfile{ID: "inspect-revoked", Version: 1, AccessMode: "full", AllowedTargets: []string{"hub", "file:fixture"}, AllowedTools: []string{"exec", "schema", "status", "system_inspect", "search", "discover", "job", "expand"}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{"sub": "inspect-client", "client_id": "inspect-client", "profile_id": "inspect-revoked", "scope": "gptadmin.read gptadmin.exec", "access_mode": "full"}
	r := requestWithAuthClaims(codeModeHostRequest(t, host), claims)
	r = s.applyAccessProfileContext(r, claims)
	call := `mcp.` + method + `('hub','status',{})`
	if method == "tools" {
		call = `tools.hub.status({})`
	}
	got, status := codeModeRun(t, s, r, map[string]any{"code": `mcp.inspect('hub','status');await call('file:fixture','system_inspect',{action:'list_directory',path:'.'});return await ` + call + `;`})
	if host.agent.callCount() != 1 {
		t.Fatalf("revocation trigger did not run exactly once: %#v", got)
	}
	if status == http.StatusOK || firstString(mapValue(got["error"]), "code") != "forbidden" {
		t.Fatalf("cached inspect ignored revoked grant: %d %#v", status, got)
	}
}
