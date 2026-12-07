package hub

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCodeModeShellSleepWithoutTimeoutReturnsHandleAndWaits(t *testing.T) {
	shortenCodeModeCallWait(t)
	host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
		if tool != "shell_exec" || args["stdin"] != "sleep 4" {
			return nil, fmt.Errorf("unexpected command %v", args)
		}
		time.Sleep(4 * time.Second)
		return codeModeShellResult(map[string]any{"returncode": 0, "stdout": "slept 4", "stderr": ""}), nil
	})
	r := codeModeHostRequest(t, host)

	out, status := codeModeRun(t, host.server, r, map[string]any{
		"code": "return await mcp.sh('fixture','sleep 4');",
	})
	result := mapValue(out["result"])
	if status != 200 || result["status"] != "running" || firstString(result, "job_id") == "" {
		t.Fatalf("initial call %d %v", status, out)
	}
	id := firstString(result, "job_id")

	done, status := codeModeRun(t, host.server, r, map[string]any{
		"code": fmt.Sprintf("return mcp.tasks.wait({taskId:%q,timeout_ms:30000});", id),
	})
	if status != 200 || firstString(mapValue(done["result"]), "status") != "completed" || !strings.Contains(string(mustJSON(t, done)), "slept 4") {
		t.Fatalf("wait %d %v", status, done)
	}
}

func TestCodeModeNestedCallSleepWithoutTimeoutReturnsHandle(t *testing.T) {
	shortenCodeModeCallWait(t)
	host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
		if tool != "shell_exec" || args["cmd"] != "sleep 4" {
			return nil, fmt.Errorf("unexpected command %v", args)
		}
		time.Sleep(4 * time.Second)
		return codeModeShellResult(map[string]any{"returncode": 0, "stdout": "slept 4", "stderr": ""}), nil
	})
	out, status := codeModeRun(t, host.server, codeModeHostRequest(t, host), map[string]any{
		"code": "return await mcp.call('shell:fixture','shell_exec',{cmd:'sleep 4'});",
	})
	result := mapValue(out["result"])
	if status != 200 || result["status"] != "running" || firstString(result, "job_id") == "" {
		t.Fatalf("nested call %d %v", status, out)
	}
}

func shortenCodeModeCallWait(t *testing.T) {
	t.Helper()
	old := codeModeDefaultCallWait
	codeModeDefaultCallWait = time.Second
	t.Cleanup(func() { codeModeDefaultCallWait = old })
}

func TestCodeModeDefaultCallWaitIsThirtySeconds(t *testing.T) {
	if codeModeDefaultCallWait != 30*time.Second {
		t.Fatalf("owner decision: default call wait is 30 s, got %v", codeModeDefaultCallWait)
	}
}
