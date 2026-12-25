//go:build unix

package hub

import (
	"fmt"
	"syscall"
	"testing"
	"time"
)

func processCPU(t *testing.T) time.Duration {
	t.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// A script that only waits must leave the CPU to other requests.
func TestCodeModeWaitingScriptLeavesCPUIdle(t *testing.T) {
	const nap = 3 * time.Second
	host := startCodeModeShellHost(t, func(_ string, args map[string]any) (any, error) {
		if args["cmd"] == "nap" {
			time.Sleep(nap)
		}
		return codeModeShellResult(map[string]any{"returncode": 0, "stdout": "done", "stderr": ""}), nil
	})
	run := func(cmd string) {
		out, status := codeModeRun(t, host.server, codeModeHostRequest(t, host), map[string]any{
			"code": fmt.Sprintf("return await mcp.call('shell:fixture','shell_exec',{cmd:%q});", cmd),
		})
		if status != 200 || firstString(out, "status") != "completed" {
			t.Fatalf("%s: %d %v", cmd, status, out)
		}
	}
	run("warm") // compile the sandbox before measuring
	cpu, started := processCPU(t), time.Now()
	run("nap")
	spent, wall := processCPU(t)-cpu, time.Since(started)
	if wall < nap {
		t.Fatalf("script did not wait: %v", wall)
	}
	t.Logf("cpu=%v wall=%v", spent, wall)
	// Without the pause the script takes more than a whole core. Idle it takes
	// about 5% here and up to 12% on a busy macOS CI runner.
	if spent > wall/3 {
		t.Fatalf("waiting script used %v CPU in %v", spent, wall)
	}
}

// Independent promise work keeps moving while another nested call is pending.
func TestCodeModePendingCallDoesNotHoldOtherPromises(t *testing.T) {
	host := startCodeModeShellHost(t, func(string, map[string]any) (any, error) {
		time.Sleep(4 * time.Second)
		return codeModeShellResult(map[string]any{"returncode": 0, "stdout": "slow", "stderr": ""}), nil
	})
	out, status := codeModeRun(t, host.server, codeModeHostRequest(t, host), map[string]any{
		"code": "const t0=Date.now(); const slow=mcp.call('shell:fixture','shell_exec',{cmd:'slow'}); const chain=(async()=>{ for(let i=0;i<500;i++) await null; await mcp.call('hub','settings_schema',{}); return Date.now()-t0; })(); const [,ms]=await Promise.all([slow,chain]); return ms;",
	})
	ms, ok := int64FromAny(out["result"])
	if status != 200 || !ok {
		t.Fatalf("%d %v", status, out)
	}
	if ms > 3000 {
		t.Fatalf("independent call finished only after %d ms", ms)
	}
}

func TestCodeModeYieldPlan(t *testing.T) {
	for _, tc := range []struct {
		idle  int
		pause time.Duration
		turns int
	}{
		{0, time.Millisecond, 1},
		{63, time.Millisecond, 1},
		{64, 2 * time.Millisecond, 32},
		{68, 32 * time.Millisecond, 32},
		{69, 50 * time.Millisecond, 32},
		{1 << 30, 50 * time.Millisecond, 32},
	} {
		if pause, turns := codeModeYieldPlan(tc.idle); pause != tc.pause || turns != tc.turns {
			t.Errorf("idle %d: %v/%d", tc.idle, pause, turns)
		}
	}
}
