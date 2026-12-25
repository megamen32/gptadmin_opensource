package hub

import (
	"context"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/partialwire"
)

func parts(texts ...string) partialwire.Batch {
	var batch partialwire.Batch
	for i, text := range texts {
		batch.Parts = append(batch.Parts, partialwire.Part{Message: text, Progress: float64(i + 1)})
	}
	return batch
}

func hideWord(value any) any { return redactSecretValues(value, []string{"hunter2-secret"}) }

func TestPartialReaderGetsEachPartOnce(t *testing.T) {
	var table partialTable
	table.add("a", parts("one", "two"), 1024, hideWord)
	first, cursor := table.after("a", 0)
	table.add("a", parts("three"), 1024, hideWord)
	second, cursor := table.after("a", cursor)
	none, _ := table.after("a", cursor)
	if len(first) != 2 || len(second) != 1 || second[0].Message != "three" || len(none) != 0 {
		t.Fatalf("%v %v %v", first, second, none)
	}
	table.forget("a")
	if table.size != 0 || table.text("a") != "" {
		t.Fatalf("%d bytes left", table.size)
	}
}

func TestPartialHidesSecretAlsoWhenCutInTwo(t *testing.T) {
	var table partialTable
	table.add("whole", parts("key hunter2-secret here"), 1024, hideWord)
	if text := table.text("whole"); strings.Contains(text, "hunter2") || !strings.Contains(text, "here") {
		t.Fatal(text)
	}
	for name, cut := range map[string][]string{"two": {"key hunter2", "-secret here", "more"}, "many": {"hunter", "2-", "secret here", "more"},
		"after a whole one": {"hunter2-secret hunt", "er2-secret here", "more"}, "beside a whole one": {"hunter2", "-secret and hunter2-secret here", "more"}} {
		table.add(name, parts(cut...), 1024, hideWord)
		if text := table.text(name); strings.Contains(text, "secret") || strings.Contains(text, "more") {
			t.Errorf("%s: %s", name, text)
		}
	}
}

func TestPartialOfAllJobsIsBounded(t *testing.T) {
	var table partialTable
	for i := range 40 {
		table.add(string(rune('A'+i)), parts(strings.Repeat("z", 1<<20)), 2<<20, func(v any) any { return v })
		if table.size > partialJobsBytes {
			t.Fatalf("%d bytes after job %d", table.size, i)
		}
	}
	if table.text("A") != "" || table.text(string(rune('A'+39))) == "" {
		t.Fatal("the oldest job must go first")
	}
}

func TestPartialKeepsNoLargeMessageAlive(t *testing.T) {
	var table partialTable
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	for i := range 16 {
		table.add(string(rune('A'+i)), parts(strings.Repeat("z", 2<<20)), 32<<10, func(v any) any { return v })
	}
	if held := int64(heap()) - int64(before); held > 4<<20 {
		t.Fatalf("%d bytes held, %d accounted", held, table.size)
	}
	runtime.KeepAlive(&table)
}

// endingContext ends the command at the moment when the waiting call looks for
// its progress stream, as an executor's answer does on a busy Hub.
type endingContext struct {
	context.Context
	end func()
}

func (c endingContext) Value(key any) any {
	if _, ours := key.(progressStreamKey); ours {
		c.end()
	}
	return c.Context.Value(key)
}

func TestWaitingCallNoticesTheEndAtOnce(t *testing.T) {
	s := New(Config{CtlToken: "test", DefaultTimeout: 5 * time.Second})
	defer s.Close()
	var ended atomic.Int64
	end := func() {
		if !s.mu.TryLock() {
			return
		}
		defer s.mu.Unlock()
		for _, job := range s.shellJobs {
			if job.Status == "queued" && ended.CompareAndSwap(0, time.Now().UnixNano()) {
				job.Status = "completed"
				s.cond.Broadcast()
			}
		}
	}
	// The end comes also if the call never looks while it waits.
	defer time.AfterFunc(100*time.Millisecond, end).Stop()
	r := httptest.NewRequest("POST", "/mcp", nil)
	r.Header.Set("Authorization", "Bearer test")
	r = r.WithContext(endingContext{r.Context(), end})
	got := s.callShellToolWithReceiptTargetForRequest(r, "shell:host", "shell:host", "shell_exec", map[string]any{"cmd": "true"}, false, 5*time.Second, "", "", nil, nil)
	if late := time.Duration(time.Now().UnixNano() - ended.Load()); late > 300*time.Millisecond || firstString(got, "status") != "completed" {
		t.Fatalf("answered %s after the end: %v", late, got)
	}
}

func TestPartialMetaKeepsOnlyTheServersOwnFields(t *testing.T) {
	got := publicPartMeta(map[string]any{"grepmesh/partial": 1, "io.gptadmin/continue": 2, "io.modelcontextprotocol/x": 3, "progressToken": 4})
	if !reflect.DeepEqual(got, map[string]any{"grepmesh/partial": 1}) {
		t.Fatal(got)
	}
}

func TestProgressStreamNumbersGrowAndAnswerIsOneEvent(t *testing.T) {
	r := httptest.NewRequest("POST", "/mcp", nil)
	r.Header.Set("Accept", "application/json, text/event-stream")
	body := map[string]any{"id": 1, "method": "tools/call", "params": map[string]any{"_meta": map[string]any{"progressToken": "t"}}}
	out := httptest.NewRecorder()
	w, r, done := withProgressStream(out, r, body)
	stream := r.Context().Value(progressStreamKey{}).(*progressStream)
	stream.send(parts("one", "two").Parts)
	stream.send(parts("again").Parts) // another call of the same script
	w.WriteHeader(500)
	_, _ = w.Write([]byte("{\n \"id\": 1}\n"))
	done()
	stream.send(parts("late").Parts)
	text := out.Body.String()
	if out.Code != 200 || out.Header().Get("Content-Type") != "text/event-stream" || strings.Contains(text, "late") ||
		!strings.Contains(text, `"progress":3`) || !strings.HasSuffix(text, "event: message\ndata: { \"id\": 1}\n\n") {
		t.Fatalf("%d %s", out.Code, text)
	}
}

func TestProgressStreamNeedsTokenAndAcceptance(t *testing.T) {
	for name, c := range map[string]struct {
		accept string
		meta   map[string]any
	}{"no token": {"text/event-stream", nil}, "json only": {"application/json", map[string]any{"progressToken": "t"}}, "bad token": {"text/event-stream", map[string]any{"progressToken": []any{}}}} {
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.Header.Set("Accept", c.accept)
		_, r, _ = withProgressStream(httptest.NewRecorder(), r, map[string]any{"id": 1, "method": "tools/call", "params": map[string]any{"_meta": c.meta}})
		if r.Context().Value(progressStreamKey{}) != nil {
			t.Error(name)
		}
	}
}
