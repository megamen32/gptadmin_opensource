package hub

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// These are narrow tests of Code Mode's failure classification and cleanup.
// The queue fixture is not evidence that a deployed child MCP is healthy.
func TestCodeModeExplicitWaitPreservesRunningHandle(t *testing.T) {
	for _, tc := range []struct {
		name        string
		runMS       int
		callerLimit time.Duration
	}{
		// A loaded runner needs seconds to hand back the running receipt; the
		// deadline must not fire before the receipt exists.
		{name: "run_deadline", runMS: 4000},
		{name: "earlier_caller_deadline", runMS: 5000, callerLimit: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			var releaseOnce sync.Once
			finish := func() { releaseOnce.Do(func() { close(release) }) }
			host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
				<-release
				return codeModeShellResult(map[string]any{"returncode": 0, "stdout": "original-job-done", "stderr": ""}), nil
			})
			defer finish()
			originalRequest := codeModeHostRequest(t, host)
			if warm, status := codeModeRun(t, host.server, originalRequest, map[string]any{"code": "return true;", "timeout_ms": 5000}); status != http.StatusOK {
				t.Fatalf("warm-up: %d %v", status, warm)
			}
			request := originalRequest
			if tc.callerLimit > 0 {
				ctx, cancel := context.WithTimeout(request.Context(), tc.callerLimit)
				defer cancel()
				request = request.WithContext(ctx)
			}
			result, status := codeModeRun(t, host.server, request, map[string]any{
				"code":       "return await mcp.call('shell:fixture','shell_exec',{cmd:'bounded classification fixture'});",
				"timeout_ms": tc.runMS,
			})
			running := mapValue(result["result"])
			id := firstString(running, "job_id", "task_id")
			if status != http.StatusOK || firstString(running, "status") != "running" || id == "" {
				t.Fatalf("lost original running receipt: %d %v", status, result)
			}
			finish()
			done, status := codeModeRun(t, host.server, originalRequest, map[string]any{
				"code":       fmt.Sprintf("return await mcp.tasks.wait(%q,{timeout_ms:5000});", id),
				"timeout_ms": 10000,
			})
			if status != http.StatusOK || !strings.Contains(string(mustJSON(t, done)), "original-job-done") {
				t.Fatalf("original job could not be collected: %d %v", status, done)
			}
			if n := host.agent.callCount(); n != 1 {
				t.Fatalf("retrieving original job repeated dispatch: %d", n)
			}
		})
	}
}

func TestCodeModeAwaitedCallCancellationIsNotUnawaited(t *testing.T) {
	for _, tc := range []struct {
		name           string
		runMS          int
		pendingCleanup bool
	}{
		{name: "receipt_during_cleanup", runMS: 1000},
		{name: "pending_cleanup", runMS: 5000, pendingCleanup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			started := make(chan struct{})
			host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
				close(started)
				<-release
				return codeModeShellResult(map[string]any{"returncode": 0, "stdout": "done", "stderr": ""}), nil
			})
			defer close(release)
			request := codeModeHostRequest(t, host)
			// Exclude the JavaScript worker's cold start from the cancellation race.
			if warm, status := codeModeRun(t, host.server, request, map[string]any{"code": "return true;", "timeout_ms": 5000}); status != http.StatusOK {
				t.Fatalf("warm-up: %d %v", status, warm)
			}
			ctx, cancel := context.WithCancel(request.Context())
			defer cancel()
			go func() {
				select {
				case <-started:
					cancel()
				case <-ctx.Done():
				}
			}()
			result, status := codeModeRun(t, host.server, request.WithContext(ctx), map[string]any{
				"code":       "return await mcp.call('shell:fixture','shell_exec',{cmd:'bounded classification fixture'});",
				"timeout_ms": tc.runMS,
			})
			failure := mapValue(result["error"])
			if status == http.StatusOK || firstString(failure, "code") != "cancelled" {
				t.Fatalf("awaited cancellation was misclassified: %d %v", status, result)
			}
			receipt := mapValue(failure["receipt"])
			if tc.pendingCleanup {
				if receipt["nested_calls_pending"] != true {
					t.Fatalf("cancellation hid unfinished cleanup: %v", result)
				}
			} else if firstString(receipt, "job_id", "task_id") == "" {
				t.Fatalf("cancellation lost the accepted job receipt: %v", result)
			}
		})
	}
}

func TestCodeModeScriptRejectionKeepsOriginalCause(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{name: "plain_rejection", code: "throw new Error('original-script-cause');"},
		{name: "rejection_with_pending_call", code: "const pending=mcp.call('shell:fixture','shell_exec',{cmd:'bounded classification fixture'}); await Promise.resolve(); throw new Error('original-script-cause');"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
				time.Sleep(100 * time.Millisecond)
				return codeModeShellResult(map[string]any{"returncode": 0, "stdout": "done", "stderr": ""}), nil
			})
			result, status := codeModeRun(t, host.server, codeModeHostRequest(t, host), map[string]any{
				"code":       tc.code,
				"timeout_ms": 5000,
			})
			failure := mapValue(result["error"])
			if status == http.StatusOK || firstString(failure, "code") != "script_error" || !strings.Contains(firstString(failure, "message"), "original-script-cause") {
				t.Fatalf("script rejection was replaced by cleanup: %d %v", status, result)
			}
		})
	}
}

func TestCodeModeNestedFailureKeepsReceiptBeforeRejection(t *testing.T) {
	host := startCodeModeShellHost(t, func(tool string, args map[string]any) (any, error) {
		return nil, fmt.Errorf("original-child-failure")
	})
	result, status := codeModeRun(t, host.server, codeModeHostRequest(t, host), map[string]any{
		"code":       "try { await mcp.call('shell:fixture','shell_exec',{cmd:'bounded classification fixture'}); } catch (e) {} throw new Error('later-script-cause');",
		"timeout_ms": 5000,
	})
	failure := mapValue(result["error"])
	receipt := mapValue(failure["receipt"])
	if status == http.StatusOK || firstString(failure, "code") != "failed" || !strings.Contains(string(mustJSON(t, receipt)), "original-child-failure") {
		t.Fatalf("script rejection overwrote the original nested failure receipt: %d %v", status, result)
	}
	if n := host.agent.callCount(); n != 1 {
		t.Fatalf("unexpected dispatch count: %d", n)
	}
}

func TestCodeModeNormalReturnStillRefusesUnawaitedCall(t *testing.T) {
	for _, tc := range []struct {
		name, countKey string
		queued         bool
	}{
		{name: "queued", countKey: "calls_not_started", queued: true},
		{name: "completed_not_collected", countKey: "calls_unobserved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan struct{})
			bridge := &codeModeBridge{pendingCalls: map[string]*codeModePendingCall{"1": {done: done}}}
			if tc.queued {
				bridge.pendingStart = []string{"1"}
			} else {
				close(done)
			}
			if !bridge.stopAsync(true) {
				t.Fatal("idle bridge did not stop")
			}
			fatal := bridge.fatalReceipt()
			if fatal == nil || fatal.code != "unawaited_calls" || intFromAny(fatal.receipt[tc.countKey]) != 1 {
				t.Fatalf("normal return hid an unawaited call: %+v", fatal)
			}
		})
	}
}

func TestCodeModeRejectionEnvelopePreservesUserResult(t *testing.T) {
	s, request := codeModeFixture(t)
	defer s.Close()
	result, status := codeModeRun(t, s, request, map[string]any{"code": "return {__codeModeError:'ordinary user data'};"})
	if status != http.StatusOK || firstString(mapValue(result["result"]), "__codeModeError") != "ordinary user data" {
		t.Fatalf("internal rejection marker collided with user result: %d %v", status, result)
	}
}

func TestCodeModeUnprintableRejectionIsFailure(t *testing.T) {
	s, request := codeModeFixture(t)
	defer s.Close()
	result, status := codeModeRun(t, s, request, map[string]any{"code": "throw {toString(){throw new Error('unprintable');}};"})
	failure := mapValue(result["error"])
	if status == http.StatusOK || firstString(failure, "code") != "script_error" || !strings.Contains(firstString(failure, "message"), "script rejected with an unreadable error") {
		t.Fatalf("unprintable rejection escaped failure handling: %d %v", status, result)
	}
}
