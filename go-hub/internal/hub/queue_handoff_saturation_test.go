package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// This scenario restarts processes, not the OS. Keep real file syncs off the shared CI disk.
func restart301Dir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "darwin" || os.Getenv("GITHUB_ACTIONS") != "true" {
		return t.TempDir()
	}
	out, err := exec.Command("hdiutil", "attach", "-nomount", "ram://1048576").Output()
	device := strings.TrimSpace(string(out))
	if err != nil || !strings.HasPrefix(device, "/dev/disk") {
		t.Fatalf("attach 512 MiB test volume: %v (%q)", err, device)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("hdiutil", "detach", device).CombinedOutput(); err != nil {
			t.Errorf("detach test volume: %v: %s", err, out)
		}
	})
	name := fmt.Sprintf("HubRestart%d", os.Getpid())
	if out, err := exec.Command("diskutil", "eraseVolume", "HFS+", name, device).CombinedOutput(); err != nil {
		t.Fatalf("format new test volume: %v: %s", err, out)
	}
	dir, err := os.MkdirTemp(filepath.Join("/Volumes", name), "fixture-")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPublicHubRestart301(t *testing.T) {
	dir := restart301Dir(t)
	hc := Config{ConfigDir: filepath.Join(dir, "hub"), CtlToken: strings.Repeat("c", 32), AdminPassword: "fixture-admin", DefaultTimeout: 10 * time.Second, PollMaxTimeout: time.Second}
	cfg := shell.Config{Name: "host", Token: strings.Repeat("t", 32), IdentityDir: filepath.Join(dir, "identity"), OutboxDir: filepath.Join(dir, "outbox"), SpillDir: filepath.Join(dir, "spill"), DefaultCwd: dir, DefaultHome: dir, QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, QueueRetry: time.Second, ExecTimeout: 5, DisableSelfUpdate: true, OutboxBackoffBase: time.Millisecond, OutboxBackoffCap: time.Millisecond}
	// Interrupt delivery, not a second command that has already started.
	cfg.ShutdownGrace = time.Duration(cfg.ExecTimeout) * time.Second
	var blocked atomic.Int64
	start := func(offline bool) (string, func(), func()) {
		h := New(hc)
		handler := h.Handler()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if offline && strings.HasSuffix(r.URL.Path, "/result") {
				blocked.Add(1)
				w.WriteHeader(503)
				return
			}
			handler.ServeHTTP(w, r)
		}))
		cfg.HubURL = srv.URL
		ex := shell.New(cfg)
		name, identity, err := ex.LocalIdentity()
		if err != nil {
			t.Fatal(err)
		}
		if err = h.RegisterLocalExecutor(name, identity, cfg.Token); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		return srv.URL, func() { go func() { done <- ex.ListenAndServeContext(ctx) }() }, func() {
			cancel()
			<-done
			ex.StopCallbacks()
			ex.Close()
			srv.Close()
			h.Close()
		}
	}
	url, run, stop := start(true)
	call := func(path, body string) map[string]any {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req, err := http.NewRequest(method, url+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+hc.CtlToken)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		if err = json.NewDecoder(res.Body).Decode(&out); err != nil || res.StatusCode != 200 {
			t.Fatalf("%s HTTP %d: %v %.300v", path, res.StatusCode, err, out)
		}
		return out
	}
	const total = 301
	ids := map[string]string{}
	submit := func(key, cmd string) string {
		body, _ := json.Marshal(map[string]any{"target": "shell:host", "tool": "shell_exec", "detail": "full", "background": true, "args": map[string]any{"cmd": cmd, "cwd": dir}, "idempotency_key": key})
		out := call("/mcp-relay/call", string(body))
		id := firstString(out, "job_id", "task_id")
		if id == "" || firstString(out, "idempotency_key") != key {
			t.Fatalf("accepted=%d missing job: %.300v", len(ids), out)
		}
		return id
	}
	cmd := func(key string) string { return "echo " + key + " >> effects" }
	for i := 0; i < total; i++ {
		key := fmt.Sprintf("job-%03d", i)
		ids[key] = submit(key, cmd(key))
	}
	t.Logf("submitted=%d", len(ids))
	run()
	deadline := time.Now().Add(30 * time.Second)
	for blocked.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	if blocked.Load() == 0 {
		t.Fatal("no interrupted delivery")
	}
	url, run, stop = start(false)
	run()
	defer stop()
	read := func(id string) map[string]any { return call("/mcp-relay/job/"+id+"?detail=full", "") }
	pending := map[string]bool{}
	for key, id := range ids {
		// ADR 0005: same operation, independent delivery. Check all 301 effects below.
		got := submit(key, cmd(key))
		if got == id || pending[got] {
			t.Fatalf("retry %s reused delivery %s", key, got)
		}
		pending[got] = true
	}
	large := submit("oversize", "touch oversized; #"+strings.Repeat("x", 9<<20))
	counts := map[string]int{}
	deadline = time.Now().Add(300 * time.Second)
	for len(pending) > 0 && time.Now().Before(deadline) {
		for id := range pending {
			out := read(id)
			status := firstString(out, "status")
			if status == "completed" || status == "failed" {
				if status == "failed" && counts[status] == 0 {
					t.Logf("first failure %.300v", out)
				}
				counts[status]++
				delete(pending, id)
			}
		}
		if len(pending) > 0 {
			time.Sleep(time.Second)
		}
	}
	t.Logf("accepted=%d refused=%d terminal=%d unresolved=%d statuses=%v", len(ids), total-len(ids), total-len(pending), len(pending), counts)
	if counts["completed"] != total {
		t.Error("missing completed receipts")
	}
	data, err := os.ReadFile(filepath.Join(dir, "effects"))
	lines := strings.Fields(string(data))
	sort.Strings(lines)
	if err != nil || len(lines) != total {
		t.Fatalf("effects=%d err=%v", len(lines), err)
	}
	for i, key := range lines {
		if key != fmt.Sprintf("job-%03d", i) {
			t.Fatalf("unexpected effect %d: %s", i, key)
		}
	}
	refusal := read(large)
	for refusal["status"] == "queued" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		refusal = read(large)
	}
	detail := mapValue(refusal["error"])
	if refusal["status"] != "failed" || detail["code"] != "durable_offer_too_large" || detail["executed"] != false {
		t.Fatalf("oversize %.300v", refusal)
	}
	if _, err = os.Stat(filepath.Join(dir, "oversized")); !os.IsNotExist(err) {
		t.Fatal("oversized command ran")
	}
}

func TestRealHubQueueSaturationRestartReadback(t *testing.T) {
	dir := t.TempDir()
	owner := New(Config{})
	defer owner.Close()
	var online atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/result") && !online.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		owner.queue(w, r)
	}))
	defer server.Close()
	const total = 301
	owner.mu.Lock()
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("job-%03d", i)
		owner.shellJobs[id] = &shellJob{ID: id, Server: "host", Status: "queued", CreatedAt: nowFloat(), ToolName: "shell_exec", RequestKey: "same-operation", Cmd: "printf x >> effect", Cwd: dir, Arguments: map[string]any{}}
		owner.shellQueues["host"] = append(owner.shellQueues["host"], id)
	}
	owner.shellJobs["independent"] = &shellJob{ID: "independent", Server: "host", Status: "queued", CreatedAt: nowFloat(), ToolName: "shell_exec", RequestKey: "other-operation", Cmd: "printf y >> independent", Cwd: dir, Arguments: map[string]any{}}
	owner.shellQueues["host"] = append(owner.shellQueues["host"], "independent")
	owner.mu.Unlock()
	cfg := shell.Config{Name: "host", Token: strings.Repeat("t", 32), IdentityDir: filepath.Join(dir, "identity"), OutboxDir: filepath.Join(dir, "outbox"), SpillDir: filepath.Join(dir, "spill"), DefaultCwd: dir, DefaultHome: dir, HubURL: server.URL, QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, QueueRetry: time.Second, ExecTimeout: 5, DisableSelfUpdate: true, OutboxBackoffBase: time.Millisecond, OutboxBackoffCap: time.Millisecond}
	bootstrap := shell.New(cfg)
	name, identity, err := bootstrap.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.RegisterLocalExecutor(name, identity, cfg.Token); err != nil {
		t.Fatal(err)
	}
	bootstrap.Close()
	start := func() (*shell.Server, context.CancelFunc, <-chan error) {
		w := shell.New(cfg)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- w.ListenAndServeContext(ctx) }()
		return w, cancel, done
	}
	w, cancel, done := start()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		owner.mu.Lock()
		queued := len(owner.shellQueues["host"])
		owner.mu.Unlock()
		if queued <= total-100 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	cancel()
	<-done
	w.StopCallbacks()
	w.Close()
	owner.mu.Lock()
	queued := len(owner.shellQueues["host"])
	owner.mu.Unlock()
	if queued == 0 || queued >= total {
		t.Fatalf("no observable saturation: queued=%d", queued)
	}
	online.Store(true)
	w, cancel, done = start()
	defer func() { cancel(); <-done; w.StopCallbacks(); w.Close() }()
	deadline = time.Now().Add(90 * time.Second)
	terminal := 0
	for time.Now().Before(deadline) {
		owner.mu.Lock()
		terminal = 0
		for id, job := range owner.shellJobs {
			if id != "independent" && (job.Status == "completed" || job.Status == "failed") {
				terminal++
			}
		}
		owner.mu.Unlock()
		owner.mu.Lock()
		independentDone := owner.shellJobs["independent"].Status == "completed"
		owner.mu.Unlock()
		if terminal == total && independentDone {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	owner.mu.Lock()
	counts := map[string]int{}
	for id, job := range owner.shellJobs {
		if id != "independent" {
			counts[job.Status]++
		}
	}
	owner.mu.Unlock()
	readbackCounts := map[string]int{}
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("job-%03d", i)
		response, found := owner.taskReceiptForRequest(nil, id, "full")
		if !found {
			t.Fatalf("Hub consumer cannot read %s", id)
		}
		readbackCounts[firstString(response, "status")]++
	}
	if readbackCounts["completed"] != total {
		t.Fatalf("Hub readback: %v", readbackCounts)
	}
	data, err := os.ReadFile(filepath.Join(dir, "effect"))
	t.Logf("accepted=%d refused=0 terminal=%d unresolved=%d statuses=%v", total, terminal, total-terminal, counts)
	other, otherErr := os.ReadFile(filepath.Join(dir, "independent"))
	deadline = time.Now().Add(5 * time.Second)
	pending := -1
	for time.Now().Before(deadline) {
		pending = 0
		for _, sub := range []string{"", ".replay", ".handoff"} {
			entries, _ := os.ReadDir(filepath.Join(cfg.OutboxDir, sub))
			for _, entry := range entries {
				if strings.HasSuffix(entry.Name(), ".json") {
					pending++
				}
			}
		}
		if pending == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil || string(data) != "x" || terminal != total || counts["completed"] != total || otherErr != nil || string(other) != "y" {
		t.Fatalf("no-loss failure effect=%q err=%v statuses=%v", data, err, counts)
	}
	if pending != 0 {
		t.Fatalf("acknowledged files not cleaned up: %d", pending)
	}
}
