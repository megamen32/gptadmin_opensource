package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// The Hub promises 1 MiB of stdin. Hub, queue and executor must all keep that
// promise: since 1249 the executor refused everything above 16 KiB in total.
func TestLargeShellInputReachesTheCommand(t *testing.T) {
	dir := t.TempDir()
	h := New(Config{ConfigDir: filepath.Join(dir, "hub"), CtlToken: strings.Repeat("c", 32), AdminPassword: "fixture-admin", DefaultTimeout: 20 * time.Second, PollMaxTimeout: time.Second, ActionSyncWait: 20 * time.Second})
	defer h.Close()
	handler := h.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// An executor built inside a test does not know its real version.
		if q := r.URL.Query(); q.Has("build_version") {
			q.Set("build_version", "1278")
			r.URL.RawQuery = q.Encode()
		}
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ex := shell.New(shell.Config{Name: "host", HubURL: srv.URL, Token: strings.Repeat("t", 32), IdentityDir: filepath.Join(dir, "identity"), OutboxDir: filepath.Join(dir, "outbox"), SpillDir: filepath.Join(dir, "spill"), DefaultCwd: dir, DefaultHome: dir, QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, QueueRetry: time.Second, ExecTimeout: 20, DisableSelfUpdate: true})
	name, identity, err := ex.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err = h.RegisterLocalExecutor(name, identity, strings.Repeat("t", 32)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ex.ListenAndServeContext(ctx) }()
	defer func() {
		cancel()
		<-done
		ex.StopCallbacks()
		ex.Close()
	}()

	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		h.mu.Lock()
		version := fmt.Sprint(h.agents["shell:host"].Meta["build_version"])
		h.mu.Unlock()
		if version == "1278" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("executor did not start polling: build %s", version)
		}
	}

	call := func(tool string, args map[string]any) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"target": "shell:host", "tool": tool, "detail": "full", "args": args})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp-relay/call", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+strings.Repeat("c", 32))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(out)
		return res.StatusCode, string(raw)
	}
	count := []any{"sh", "-c", "echo run >> runs; echo got-$(($(wc -c)))-bytes"}
	runs := func() int {
		raw, _ := os.ReadFile(filepath.Join(dir, "runs"))
		return strings.Count(string(raw), "run")
	}

	want := 0
	for _, c := range []struct {
		name, stdin string
	}{
		{"14 KiB", strings.Repeat("x", 14<<10)},
		{"77 KiB", strings.Repeat("x", 77<<10)},
		{"1 MiB", strings.Repeat("x", 1<<20)},
		{"1 MiB escaped by JSON", strings.Repeat("<", 1<<20)},
	} {
		want++
		_, out := call("shell_exec", map[string]any{"argv": count, "stdin": c.stdin})
		if !strings.Contains(out, fmt.Sprintf("got-%d-bytes", len(c.stdin))) || runs() != want {
			t.Errorf("%s of stdin: runs=%d want=%d answer %.400s", c.name, runs(), want, out)
			want = runs()
		}
	}
	h.mu.Lock()
	jobs := len(h.shellJobs)
	h.mu.Unlock()
	_, out := call("shell_exec", map[string]any{"argv": count, "stdin": strings.Repeat("x", 1<<20+1)})
	h.mu.Lock()
	queued := len(h.shellJobs) - jobs
	h.mu.Unlock()
	if !strings.Contains(out, "file_share") || queued != 0 || runs() != want {
		t.Errorf("stdin over 1 MiB: queued=%d runs=%d answer %.400s", queued, runs(), out)
	}

	if _, out := call("shell_exec", map[string]any{"cmd": "echo long-command-ran; #" + strings.Repeat("x", 40<<10)}); !strings.Contains(out, "long-command-ran") {
		t.Errorf("40 KiB command: %.400s", out)
	}
	path := filepath.Join(dir, "large.txt")
	_, out = call("file_editor", map[string]any{"action": "create", "path": path, "content": strings.Repeat("line\n", 60<<10)})
	if info, err := os.Stat(path); err != nil || info.Size() != 300<<10 {
		t.Errorf("300 KiB file: %v %.400s", err, out)
	}
	path = filepath.Join(dir, "huge.txt")
	_, out = call("file_editor", map[string]any{"action": "create", "path": path, "content": strings.Repeat("x", 9<<20)})
	if _, err := os.Stat(path); !os.IsNotExist(err) || !strings.Contains(out, "durable_offer_too_large") || !strings.Contains(out, "file_share") {
		t.Errorf("9 MiB of arguments: %v %.400s", err, out)
	}
}
