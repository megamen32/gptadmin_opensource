package hub

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCodeModeShellErgonomics(t *testing.T) {
	host := codeModeQuotedShellHost(t)
	r := codeModeHostRequest(t, host)
	run := func(t *testing.T, code string, ms int) map[string]any {
		body, status := codeModeRun(t, host.server, r, map[string]any{"code": code, "timeout_ms": ms})
		if status != 200 {
			t.Fatalf("exec %d %v", status, body)
		}
		return body
	}
	t.Run("template", func(t *testing.T) {
		const literal = "\\( $HOME '\""
		const ticks = "`echo literal`"
		const value = "a'b;rm -rf /"
		code := "return await mcp.sh('fixture')`rm() { return 99; }; cat <<'END'\n" + literal + "\n${mcp.raw('`echo literal`')}\nEND\nprintf '%s' ${\"a'b;rm -rf /\"}`"
		got := mapValue(run(t, code, 10000)["result"])
		if got["stdout"] != literal+"\n"+ticks+"\n"+value {
			t.Fatal(got)
		}
		args := mapValue(host.agent.callsFor("shell_exec")[0]["args"])
		want := "rm() { return 99; }; cat <<'END'\n" + literal + "\n" + ticks + "\nEND\nprintf '%s' 'a'\"'\"'b;rm -rf /'"
		if len(outputRows(args["argv"])) != 3 || outputRows(args["argv"])[0] != "bash" || outputRows(args["argv"])[1] != "-c" || args["stdin"] != want {
			t.Fatalf("wire %v", args)
		}
	})
	t.Run("envelope", func(t *testing.T) {
		got := mapValue(run(t, "return await mcp.shell('shell:fixture',['printf','ok'])", 10000)["result"])
		if got["ok"] != true || got["stdout"] != "ok" || got["stderr"] != "" || got["truncated"] != false || intFromAny(got["duration_ms"]) != 4 {
			t.Fatal(got)
		}
	})
	t.Run("suggestion", func(t *testing.T) {
		body, _ := codeModeRun(t, host.server, r, map[string]any{"code": "return await mcp.sh('fixtur','true')"})
		msg := firstString(mapValue(body["error"]), "message")
		for _, part := range []string{"fixtur", "fixture", "online", "mcp.discover"} {
			if !strings.Contains(msg, part) {
				t.Fatal(msg)
			}
		}
	})
	t.Run("clamp", func(t *testing.T) {
		body, status := codeModeRun(t, host.server, r, map[string]any{"code": "return 1", "timeout_ms": 70000, "verbose": true})
		if status != 200 || intFromAny(mapValue(body["limits"])["timeout_ms"]) != 70000 {
			t.Fatalf("explicit timeout was not honored: %d %#v", status, body)
		}
	})
}
func TestCodeModeShellErgonomicsHandoff(t *testing.T) {
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
		if tool != "shell_exec" || args["stdin"] != "sleep 70" {
			return nil, fmt.Errorf("unexpected command %v", args)
		}
		<-release // Simulate a 70-second command outliving the exec wait.
		return codeModeShellResult(map[string]any{"returncode": 0, "stdout": "slow done", "stderr": ""}), nil
	})
	s, r := host.server, codeModeHostRequest(t, host)
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	out, status := codeModeRun(t, s, r.WithContext(ctx), map[string]any{"code": "const receipt=await mcp.sh('fixture','sleep 70');return {...receipt,continued:true}", "timeout_ms": 10000})
	got := mapValue(out["result"])
	id := firstString(got, "job_id")
	wait := mapValue(got["wait"])
	if status != 200 || got["continued"] != true || got["status"] != "running" || id == "" || got["next_step"] == nil || wait["call"] != "mcp.tasks.wait" || mapValue(wait["args"])["taskId"] != id {
		t.Fatalf("%d %v", status, out)
	}
	poll, status := codeModeRun(t, s, r, map[string]any{"code": fmt.Sprintf("return mcp.tasks.wait({taskId:%q,timeout_ms:0})", id)})
	if status != 200 || mapValue(poll["result"])["status"] != "working" {
		t.Fatalf("poll %d %v", status, poll)
	}
	finish()
	done, status := codeModeRun(t, s, r, map[string]any{"code": "return " + firstString(got, "next_step"), "timeout_ms": 5000})
	if status != 200 || mapValue(done["result"])["status"] != "completed" || !strings.Contains(string(mustJSON(t, done)), "slow done") || host.agent.callCount() != 1 {
		t.Fatalf("readback %d %v", status, done)
	}

}
