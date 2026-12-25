package hub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func testUnanswered(t *testing.T, dir string) (*unansweredOperations, *time.Time) {
	t.Helper()
	now := time.Now()
	u := newUnansweredOperations(dir)
	u.clock = func() time.Time { return now }
	return u, &now
}

func TestEqualCommandsAreSeparateOnceAnswered(t *testing.T) {
	u, _ := testUnanswered(t, t.TempDir())
	first, second := &operationRequest{}, &operationRequest{}
	a, _ := u.begin(first, "same")
	b, repeated := u.begin(second, "same") // both wait at once
	u.settle(first, true)
	u.settle(second, true)
	c, again := u.begin(&operationRequest{}, "same")
	if a == b || b == c || a == c || repeated || again {
		t.Fatalf("a command a person wanted twice was merged: %s %s %s", a, b, c)
	}
}

func TestRepeatAfterLostAnswerKeepsTheKeyOnce(t *testing.T) {
	u, now := testUnanswered(t, t.TempDir())
	lost := &operationRequest{}
	a, _ := u.begin(lost, "same")
	u.settle(lost, false)
	if other, repeated := u.begin(&operationRequest{}, "other"); other == a || repeated {
		t.Fatal("another command took the key")
	}
	retry := &operationRequest{}
	b, repeated := u.begin(retry, "same")
	if a != b || !repeated {
		t.Fatal("the repeat would run a second time")
	}
	u.settle(retry, true)
	if c, repeated := u.begin(&operationRequest{}, "same"); c == a || repeated {
		t.Fatal("an answered repeat was reused")
	}
	late := &operationRequest{}
	d, _ := u.begin(late, "late")
	u.settle(late, false)
	*now = now.Add(unansweredWindow + time.Second)
	if e, repeated := u.begin(&operationRequest{}, "late"); e == d || repeated {
		t.Fatal("the window never closes")
	}
}

func TestLostAnswerSurvivesHubRestart(t *testing.T) {
	dir := t.TempDir()
	u, _ := testUnanswered(t, dir)
	answered, cut := &operationRequest{}, &operationRequest{}
	u.begin(answered, "answered")
	key, _ := u.begin(cut, "cut")
	u.settle(answered, true)
	next, _ := testUnanswered(t, dir) // the first Hub was killed here
	if _, repeated := next.begin(&operationRequest{}, "answered"); repeated {
		t.Fatal("an answered command came back")
	}
	retry := &operationRequest{}
	if got, repeated := next.begin(retry, "cut"); got != key || !repeated {
		t.Fatal("the restart forgot the unanswered command")
	}
	next.settle(retry, true)
	left, _ := filepath.Glob(filepath.Join(dir, "unanswered-operations", "*"))
	if len(left) != 1 { // only the unsettled "answered" probe above
		t.Fatalf("notes left behind: %v", left)
	}
	if info, err := os.Stat(left[0]); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("note permissions: %v %v", info, err)
	}
}

// The executor forgets a finished command 15 minutes after its end, so an older
// key would run the command again under the name of a repeat.
func TestRepeatNeverOutlivesTheExecutorsMemory(t *testing.T) {
	dir := t.TempDir()
	u, now := testUnanswered(t, dir)
	long := &operationRequest{}
	key, _ := u.begin(long, "script")
	*now = now.Add(operationNumberMaxAge + time.Second)
	u.settle(long, false)
	if again, repeated := u.begin(&operationRequest{}, "script"); again == key || repeated {
		t.Fatal("a command started too long ago was called a repeat")
	}

	path := filepath.Join(dir, "unanswered-operations", "left-by-a-stopped-hub")
	raw := fmt.Sprintf(`{"match":"stopped","key":"old","started":%d}`, time.Now().Add(-20*time.Minute).Unix())
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	next, _ := testUnanswered(t, dir)
	if again, repeated := next.begin(&operationRequest{}, "stopped"); again == "old" || repeated {
		t.Fatal("a Hub started 20 minutes later revived an old key")
	}
}

func TestLostNotesAreBounded(t *testing.T) {
	dir := t.TempDir()
	u, _ := testUnanswered(t, dir)
	for i := range unansweredLimit + 5 {
		request := &operationRequest{}
		u.begin(request, strconv.Itoa(i))
		u.settle(request, false)
	}
	if len(u.lost) > unansweredLimit {
		t.Fatalf("%d notes kept, limit %d", len(u.lost), unansweredLimit)
	}
	retry := &operationRequest{}
	if _, repeated := u.begin(retry, "0"); !repeated {
		t.Fatal("a full store forgot an earlier note")
	}
	u.settle(retry, true)
	request := &operationRequest{}
	key, _ := u.begin(request, "after room")
	u.settle(request, false)
	if again, repeated := u.begin(&operationRequest{}, "after room"); again != key || !repeated {
		t.Fatal("an answered command did not make room")
	}
}

func TestLostConnectionCountsBeforeHandlerReturns(t *testing.T) {
	s := &Server{unanswered: newUnansweredOperations("")}
	ctx, cancel := context.WithCancel(t.Context())
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	s.trackAnswers(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		key, _, _ := s.keyForOperation(r, "shell:a", "shell_exec", map[string]any{"cmd": "x"})
		cancel()
		retry := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			s.unanswered.mu.Lock()
			waiting := len(s.unanswered.lost)
			s.unanswered.mu.Unlock()
			if waiting == 1 || time.Now().After(deadline) {
				break
			}
		}
		if again, _, repeated := s.keyForOperation(retry, "shell:a", "shell_exec", map[string]any{"cmd": "x"}); again != key || !repeated {
			t.Error("a repeat during the first run would run beside it")
		}
	})).ServeHTTP(httptest.NewRecorder(), r)
}

func TestNumberedRequestDerivesStableKeys(t *testing.T) {
	keys := func(number string) [3]string {
		request := &operationRequest{number: number}
		return [3]string{request.numberedKey("a"), request.numberedKey("a"), request.numberedKey("b")}
	}
	first := keys("n1")
	if first != keys("n1") || first[0] == first[1] || first[0] == first[2] || first == keys("n2") {
		t.Fatalf("unstable or merged keys: %v", first)
	}
	if (&operationRequest{}).numberedKey("a") != "" || (*operationRequest)(nil).numberedKey("a") != "" {
		t.Fatal("a request without a number got one")
	}
}

func TestOperationNumberAge(t *testing.T) {
	issued := time.UnixMilli(0x0193f8a1b2c3)
	const number = "0193f8a1-b2c3-7abc-8def-0123456789ab"
	for name, c := range map[string]struct {
		number string
		after  time.Duration
		want   bool
	}{
		"fresh":        {number, time.Minute, false},
		"old":          {number, 11 * time.Minute, true},
		"random uuid4": {"0193f8a1-b2c3-4abc-8def-0123456789ab", time.Hour, false},
		"own form":     {"build-42", time.Hour, false},
	} {
		if got := operationNumberTooOld(c.number, issued.Add(c.after)); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestRepeatedCallNoteStandsBesideTheOutput(t *testing.T) {
	stored := map[string]any{"stdout": "x"}
	response := map[string]any{"status": "completed", "response": map[string]any{"structuredContent": map[string]any{"result": stored}}}
	noteRepeatedCall(response)
	shown := mapValue(mapValue(mapValue(response["response"])["structuredContent"])["result"])
	if shown["repeated_call"] != repeatedCallNote("completed") || shown["stdout"] != "x" || stored["repeated_call"] != nil {
		t.Fatalf("note misplaced or stored receipt changed: %v %v", response, stored)
	}
	failed := map[string]any{"status": "failed", "error": "task_outcome_unknown"}
	if noteRepeatedCall(failed); failed["repeated_call"] != repeatedCallNote("failed") || failed["repeated_call"] == repeatedCallNote("completed") {
		t.Fatalf("an unknown outcome was hidden or presented as a result: %v", failed)
	}
	running := map[string]any{"status": "running", "job_id": "j"}
	noteRepeatedCall(running)
	if codeModeRunningReceipt(running, "shell:a", "shell_exec")["repeated_call"] != repeatedCallNote("running") ||
		codeModeCallPayload(failed, http.StatusOK, "shell:a", "shell_exec")["repeated_call"] == nil {
		t.Fatal("a script never learns that it got the earlier call")
	}
}

// A harness repeats a whole script under its own number. Every write inside must
// reach the executor as the same operation, and equal lines must stay apart.
func TestNumberedScriptRepeatsAsTheSameOperations(t *testing.T) {
	s, r := taskBridgeFixture(t)
	claims := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	claims["connection_id"] = "fixture-grant"
	const code = "for (let i=0;i<2;i++) await mcp.tasks.start('shell:fixture','shell_exec',{cmd:'printf twice'}); return 1;"
	run := func(number string) {
		s.trackAnswers(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if err := s.acceptOperationNumber(r, map[string]any{"com.gptadmin/operationID": number}); err != nil {
				t.Error(err)
			}
			if out, status := codeModeRun(t, s, r, map[string]any{"code": code}); status != http.StatusOK {
				t.Errorf("%d %v", status, out)
			}
		})).ServeHTTP(httptest.NewRecorder(), r)
	}
	operations := func() (int, int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		keys := map[string]bool{}
		for _, job := range s.shellJobs {
			keys[job.RequestKey] = true
		}
		return len(s.shellJobs), len(keys)
	}
	run("harness-1")
	run("harness-1")
	if jobs, keys := operations(); jobs != 4 || keys != 2 {
		t.Fatalf("repeat of a numbered script: jobs=%d operations=%d, want 4 and 2", jobs, keys)
	}
	run("harness-2")
	if jobs, keys := operations(); jobs != 6 || keys != 4 {
		t.Fatalf("a new number must run again: jobs=%d operations=%d, want 6 and 4", jobs, keys)
	}
	if err := s.acceptOperationNumber(r, map[string]any{"com.gptadmin/operationID": "0193f8a1-b2c3-7abc-8def-0123456789ab"}); err != errOperationNumberTooOld {
		t.Fatalf("an old number was accepted: %v", err)
	}
}

// ChatGPT opens every chat over one connection. The answer lost by one chat must
// not become the result of an equal call from another, which a child MCP that
// tells chats apart would then never see.
func TestLostAnswerIsRepeatedOnlyWithinItsChat(t *testing.T) {
	s := &Server{unanswered: newUnansweredOperations("")}
	call := func(chat string) (string, bool, *operationRequest) {
		request := &operationRequest{}
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r = r.WithContext(context.WithValue(r.Context(), operationRequestKey{}, request))
		if chat != "" {
			r = requestWithCallerChat(r, map[string]any{"_meta": map[string]any{"openai/session": chat}})
		}
		key, _, repeated := s.keyForOperation(r, "mcp:shell:a:herder", "whoami", map[string]any{})
		return key, repeated, request
	}
	first, _, lost := call("chat-one")
	s.unanswered.settle(lost, false)
	for _, other := range []string{"chat-two", ""} {
		if key, repeated, _ := call(other); key == first || repeated {
			t.Fatalf("chat %q got the answer of another chat", other)
		}
	}
	if key, repeated, _ := call("chat-one"); key != first || !repeated {
		t.Fatal("the same chat would run its command a second time")
	}
}
