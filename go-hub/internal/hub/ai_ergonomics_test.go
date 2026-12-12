package hub

import (
	"os"
	"strings"
	"testing"
)

func TestSearchFindsActionFromSchemaEnumAndIgnoresSettingsNoise(t *testing.T) {
	index, err := newToolSearchIndex()
	if err != nil {
		t.Fatal(err)
	}
	manage := map[string]any{"type": "object", "properties": map[string]any{"action": map[string]any{"type": "string", "enum": []string{"list", "restart", "status"}}, "ref": map[string]any{"type": "string"}}}
	rows := []map[string]any{
		{"target": "control:node-a", "name": "mcp_manage", "title": "", "description": "Inspect or manage child MCP definitions on this ShellMCP host", "labels": "node MCP child lifecycle", "settings": "", "inputSchema": manage},
		{"target": "control:hub", "name": "settings", "title": "Hub settings", "description": "Typed Hub settings schema", "labels": "control configuration persisted settings", "settings": settingsSearchText(map[string]any{"settings": []any{map[string]any{"key": "mcp_offline_after_seconds", "title": "Порог offline", "description": "Считать агент offline", "restart_required": false}}})},
	}
	hits, err := index.search("restart stdio child mcp", "", 5, rows)
	if err != nil || len(hits) == 0 || firstString(hits[0], "name") != "mcp_manage" {
		t.Fatalf("want mcp_manage first, hits=%v err=%v", hits, err)
	}
	for _, hit := range hits {
		if _, leaked := hit["settingSchema"]; leaked {
			t.Fatal("search hit must not embed the settings schema blob")
		}
	}
}

func TestSchemaSearchTerms(t *testing.T) {
	got := schemaSearchTerms(map[string]any{"properties": map[string]any{"action": map[string]any{"enum": []any{"restart", "oauth_start"}}, "_connection_scope": map[string]any{}}})
	if got != "action oauth_start restart" {
		t.Fatalf("got %q", got)
	}
}

func TestMCPCallChildResultIsUnwrapped(t *testing.T) {
	response := map[string]any{"response": map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": "Child MCP tool completed"}},
		"structuredContent": map[string]any{"ref": "herder", "name": "sessions", "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"a":1}`}}, "structuredContent": map[string]any{"a": 1}}},
	}}
	got := mapValue(codeModeUsableValueForTool(response, "control:node-100", "mcp_call"))
	if intFromAny(got["a"]) != 1 || got["result"] != nil || got["content"] != nil {
		t.Fatalf("want bare child value, got %v", got)
	}
	textOnly := map[string]any{"response": map[string]any{"structuredContent": map[string]any{"ref": "x", "name": "y", "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "plain words"}}}}}}
	if got := mapValue(codeModeUsableValueForTool(textOnly, "control:h", "mcp_call")); got["text"] != "plain words" {
		t.Fatalf("text child reply: %v", got)
	}
}

func TestShellExecResultCarriesOkAndExitCode(t *testing.T) {
	response := map[string]any{"response": map[string]any{"structuredContent": map[string]any{"stdout": "hi\n", "returncode": 0}}}
	got := mapValue(codeModeUsableValueForTool(response, "shell:h", "shell_exec"))
	if got["ok"] != true || intFromAny(got["exit_code"]) != 0 || got["stdout"] != "hi\n" {
		t.Fatalf("got %v", got)
	}
}

func TestShellHelperAcceptsRunAsUser(t *testing.T) {
	if !strings.Contains(codeModeAPISource, "'run_as_user'") || !strings.Contains(codeModeAPISource, "args.run_as_user=opts.run_as_user") {
		t.Fatal("mcp.shell/mcp.sh must forward run_as_user")
	}
}

func TestHubLogsHint(t *testing.T) {
	// This is an integration check of the native reader. Tests may themselves
	// run under a systemd service, so use the real cgroup instead of assuming
	// that the fallback unit applies. The parser is independently table-tested.
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	unit := systemdUnitFromCgroup(string(raw))
	plain, namespaced := "", ""
	if hubJournalUnit.MatchString(unit) {
		plain = "journalctl -u " + unit
		namespaced = "journalctl --namespace=application -u " + unit
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"namespaced", map[string]string{"INVOCATION_ID": "x", "GPTADMIN_LOG_NAMESPACE": " application "}, namespaced},
		{"plain", map[string]string{"INVOCATION_ID": "x"}, plain},
		{"outside-systemd", nil, ""},
		{"explicit-override", map[string]string{"GPTADMIN_LOGS_HINT": " tail -f /tmp/hub.log \n"}, "tail -f /tmp/hub.log"},
		{"override-systemd", map[string]string{"INVOCATION_ID": "x", "GPTADMIN_LOG_NAMESPACE": "application", "GPTADMIN_LOGS_HINT": "custom logs"}, "custom logs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hubLogsHint(func(k string) string { return tc.env[k] }); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestScriptTaskViewUnwrapsCompletedShellResult(t *testing.T) {
	task := map[string]any{"status": "completed", "_meta": map[string]any{"io.gptadmin/taskProgress": map[string]any{"target": "shell:h", "tool": "shell_exec"}},
		"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "{...huge...}"}}, "structuredContent": map[string]any{"job_id": "j", "response": map[string]any{"structuredContent": map[string]any{"result": map[string]any{"stdout": "ok\n", "returncode": 0}, "server": "h"}}}}}
	got := mapValue(scriptTaskView(task)["result"])
	if got["stdout"] != "ok\n" || got["ok"] != true || got["content"] != nil {
		t.Fatalf("got %v", got)
	}
	if mapValue(mapValue(task["result"])["structuredContent"])["job_id"] != "j" {
		t.Fatal("input task must not be mutated")
	}
}

func TestChildTaskRoute(t *testing.T) {
	target, tool, args, ok := childTaskRoute("control:node-100", "mcp_call", map[string]any{"ref": "agent-herder", "name": "wait", "arguments": map[string]any{"x": 1}})
	if !ok || target != "mcp:shell:node-100:agent-herder" || tool != "wait" || intFromAny(args["x"]) != 1 {
		t.Fatalf("got %v %v %v %v", target, tool, args, ok)
	}
	if _, _, _, ok := childTaskRoute("control:h", "mcp_call", map[string]any{"ref": "r", "name": "n", "_connection_scope": "s"}); ok {
		t.Fatal("scoped call must keep the control path")
	}
	if _, _, _, ok := childTaskRoute("shell:h", "shell_exec", map[string]any{}); ok {
		t.Fatal("non-control target rewritten")
	}
	if slowChildCallHint("control:h", "mcp_call", "failed", 502, "") == "" || slowChildCallHint("control:h", "mcp_call", "failed", 400, "bad args") != "" {
		t.Fatal("hint only for gateway/timeouts")
	}
}

func TestScriptTaskViewKeepsChildFailure(t *testing.T) {
	child := map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"code":"instance_or_session_required"}`}}, "isError": true, "structuredContent": map[string]any{"code": "instance_or_session_required"}}
	task := map[string]any{"status": "completed", "_meta": map[string]any{"io.gptadmin/taskProgress": map[string]any{"target": "shell:node-100", "tool": "mcp_call"}},
		"result": map[string]any{"structuredContent": map[string]any{"response": map[string]any{"structuredContent": map[string]any{"server": "node-100", "result": map[string]any{"structuredContent": map[string]any{"name": "sessions", "ref": "agent-herder", "result": child}}}}}}}
	view := scriptTaskView(task)
	if view["ok"] != false || view["error"] != "instance_or_session_required" || mapValue(view["result"])["isError"] != true {
		t.Fatalf("child failure lost: %v", view)
	}
}

func TestSystemdUnitFromCgroup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cgroup string
		want   string
	}{
		{"empty", "", ""},
		{"unified-root", "0::/\n", ""},
		{"native-node", "0::/system.slice/system-gptadmin\\x2dnode.slice/gptadmin-node@node-100.service\n", "gptadmin-node@node-100.service"},
		{"nested-scope", "0::/system.slice/gptadmin-node@node.service/executor.scope\n", "gptadmin-node@node.service"},
		{"legacy-controllers", "11:memory:/\n1:name=systemd:/system.slice/gptadmin-hub.service\n", "gptadmin-hub.service"},
		{"session-scope", "0::/user.slice/user-1000.slice/session-3.scope\n", ""},
		{"service-substring", "0::/system.slice/not.service.scope\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := systemdUnitFromCgroup(tc.cgroup); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCodeModeSourceFromCall(t *testing.T) {
	src, errText := codeModeSource(map[string]any{"call": map[string]any{"target": "shell:h", "tool": "shell_exec", "args": map[string]any{"cmd": `echo "it's" \ ok`}}})
	if errText != "" || !strings.Contains(src, `"cmd":"echo \"it's\" \\ ok"`) {
		t.Fatalf("src=%s err=%s", src, errText)
	}
	if _, e := codeModeSource(map[string]any{"code": "return 1", "call": map[string]any{"target": "a", "tool": "b"}}); e == "" {
		t.Fatal("code+call must be refused")
	}
	if _, e := codeModeSource(map[string]any{}); e == "" {
		t.Fatal("empty must be refused")
	}
}

func TestCodeModeSourceAcceptsCallAsJSONText(t *testing.T) {
	if _, e := codeModeSource(map[string]any{"call": `{"target":"hub","tool":"status","args":{}}`}); e != "" {
		t.Fatal(e)
	}
}
