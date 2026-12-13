package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

func TestLegacyOutboxScanKeepsBoundedCache(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	s := New(Config{Name: "mac", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: srv.URL})
	defer s.Close()
	if err := os.MkdirAll(s.cfg.OutboxDir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("legacy-%04d", i)
		if err := s.storeOutbox(hub.TaskResult{ID: id, Result: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("legacy-%04d", i)
		path := filepath.Join(s.cfg.OutboxDir, id+".json")
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		s.outboxOwnReceipt(path, id, info)
	}
	s.outboxCheckedMu.Lock()
	count := len(s.outboxChecked)
	s.outboxCheckedMu.Unlock()
	if count > 256 {
		t.Fatalf("unbounded legacy cache: %d", count)
	}
}

func TestStorageStatsLegacyFilesBoundedAllocations(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: filepath.Join(dir, "identity"), OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	if err := os.MkdirAll(s.cfg.OutboxDir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2000; i++ {
		if err := os.WriteFile(filepath.Join(s.cfg.OutboxDir, fmt.Sprintf("foreign-%04d", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	stats := s.storageStats()
	runtime.ReadMemStats(&after)
	if stats.OutboxDepth != 0 || after.TotalAlloc-before.TotalAlloc > 8<<20 {
		t.Fatalf("unexpected stats or scan allocation: %+v %d", stats, after.TotalAlloc-before.TotalAlloc)
	}
}

func TestAcceptedJobReplaySurvivesFullSpoolAndRestart(t *testing.T) {
	dir := t.TempDir()
	var online atomic.Bool
	var received atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online.Load() {
			w.WriteHeader(503)
			return
		}
		received.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	cfg := Config{Name: "mac", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: srv.URL, OutboxBackoffBase: time.Nanosecond, OutboxBackoffCap: time.Nanosecond}
	s := New(cfg)
	op := strings.Repeat("1", 64)
	s.performOperation(op, hub.TaskResult{ID: "original"}, "input", func() hub.TaskResult { return hub.TaskResult{ID: "original", Result: "ok"} })
	for i := 0; i < 300; i++ {
		s.performOperation(op, hub.TaskResult{ID: fmt.Sprintf("duplicate-%03d", i)}, "input", func() hub.TaskResult { t.Fatal("duplicate executed"); return hub.TaskResult{} })
	}
	s.Close()
	next := New(cfg)
	defer next.Close()
	online.Store(true)
	for pass := 0; pass < 5; pass++ {
		for _, d := range []string{cfg.OutboxDir, filepath.Join(cfg.OutboxDir, ".replay")} {
			entries, _ := os.ReadDir(d)
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".retry") {
					_ = os.Remove(filepath.Join(d, e.Name()))
				}
			}
		}
		next.flushOutbox(context.Background())
	}
	if received.Load() != 301 {
		t.Fatalf("accepted jobs not delivered: got %d want 301", received.Load())
	}
}

func TestOfflineReplayPrimaryRetryKeepsPackedReceipts(t *testing.T) {
	var online atomic.Bool
	var delivered sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online.Load() {
			w.WriteHeader(503)
			return
		}
		var out hub.TaskResult
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Error(err)
		}
		if _, loaded := delivered.LoadOrStore(out.ID, out.Result); loaded {
			t.Errorf("duplicate delivery %s", out.ID)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	s := New(Config{Name: "host", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: srv.URL})
	defer s.Close()
	for _, id := range []string{"first", "second", "first"} {
		s.deliverOperationReplay(hub.TaskResult{ID: id, Result: id}, strings.Repeat("a", 64))
	}
	replay := filepath.Join(s.cfg.OutboxDir, ".replay")
	if err := os.Remove(retryPath(filepath.Join(replay, "first.json"))); err != nil {
		t.Fatal(err)
	}
	online.Store(true)
	s.flushOutbox(context.Background())
	for _, id := range []string{"first", "second"} {
		if got, _ := delivered.Load(id); got != id {
			t.Fatalf("missing receipt %s", id)
		}
	}
}

func TestUnstagedDirectKeyedDispatchIsRefused(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	op := strings.Repeat("a", 64)
	called := false
	_, err := s.startOperationDispatch(context.Background(), op, "job", false, func(context.Context) { called = true })
	if err == nil || called {
		t.Fatal("keyed direct dispatch accepted without durable reservation")
	}
}

func TestOperationCrashCleanup(t *testing.T) {
	const op = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const child = "TEST_EXECUTOR_OPERATION_CRASH"
	if dir := os.Getenv(child); dir != "" {
		s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
		s.performOperation(op, hub.TaskResult{ID: "first"}, "input", func() hub.TaskResult {
			if os.WriteFile(filepath.Join(dir, "effect"), []byte("x"), 0600) != nil {
				os.Exit(2)
			}
			os.Exit(19)
			return hub.TaskResult{}
		})
		os.Exit(3)
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestOperationCrashCleanup$")
	cmd.Env = append(os.Environ(), child+"="+dir)
	if err := cmd.Run(); err == nil || cmd.ProcessState.ExitCode() != 19 {
		t.Fatal(err)
	}
	cfg := Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), ReplayWindow: time.Second}
	s := New(cfg)
	defer s.Close()
	index := sha256.Sum256([]byte(op))[0]
	for _, hours := range []int{1, 48} {
		if err := s.pruneOperations(index, time.Now().Add(time.Duration(hours)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	s.performOperation(op, hub.TaskResult{ID: "next"}, "input", func() hub.TaskResult { t.Fatal("orphan was rerun"); return hub.TaskResult{} })
	data, err := os.ReadFile(filepath.Join(cfg.OutboxDir, "first.json"))
	if err != nil || !strings.Contains(string(data), "task_outcome_unknown") {
		t.Fatalf("lost orphan receipt: %s %v", data, err)
	}
}

func TestRetryAfterCrashBetweenOperationAndDispatchClaim(t *testing.T) {
	const env = "TEST_OPERATION_BEFORE_DISPATCH"
	op := strings.Repeat("5", 64)
	if dir := os.Getenv(env); dir != "" {
		s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
		s.performOperation(op, hub.TaskResult{ID: "old"}, "input", func() hub.TaskResult { os.Exit(23); return hub.TaskResult{} })
		os.Exit(2)
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe, "-test.run=^TestRetryAfterCrashBetweenOperationAndDispatchClaim$")
	child.Env = append(os.Environ(), env+"="+dir)
	if err := child.Run(); err == nil || child.ProcessState.ExitCode() != 23 {
		t.Fatal(err)
	}
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	s.performOperation(op, hub.TaskResult{ID: "new"}, "input", func() hub.TaskResult { t.Fatal("duplicate executed"); return hub.TaskResult{} })
	data, err := os.ReadFile(filepath.Join(s.cfg.OutboxDir, "old.json"))
	if err != nil || !strings.Contains(string(data), "task_outcome_unknown") {
		t.Fatal("missing orphan outcome", err)
	}
}

func TestClaimedExecutionReportsRunningPIDBeforeFinal(t *testing.T) {
	dir := t.TempDir()
	events := make(chan string, 4)
	var progress hub.LaunchProcess
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/progress") {
			var msg struct {
				Process hub.LaunchProcess `json:"process"`
			}
			_ = json.NewDecoder(r.Body).Decode(&msg)
			progress = msg.Process
			events <- "progress"
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/result") {
			var msg hub.TaskResult
			_ = json.NewDecoder(r.Body).Decode(&msg)
			if msg.Process == nil || *msg.Process != progress {
				t.Error("terminal process differs")
			}
			events <- "result"
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	s := New(Config{Name: "mac", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: srv.URL, DefaultCwd: dir})
	defer s.Close()
	op := strings.Repeat("f", 64)
	id := "job-first"
	done := make(chan struct{})
	req := shell.Request{Cmd: "while [ ! -e release ]; do sleep 0.05; done", Cwd: dir, Timeout: 10}
	go func() { defer close(done); s.operationShellCallback(op, id, req)(context.Background()) }()
	select {
	case e := <-events:
		if e != "progress" || progress.PID <= 0 {
			t.Fatal(e, progress)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no running progress")
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-events:
		if e != "result" {
			t.Fatal(e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no terminal receipt")
	}
	<-done
	s.operationShellCallback(op, "job-retry", req)(context.Background())
	select {
	case e := <-events:
		if e != "result" {
			t.Fatal("replay spawned a process", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no retry receipt")
	}
}

func TestRetryWaitsForRunningOperation(t *testing.T) {
	dir := t.TempDir()
	op := strings.Repeat("9", 64)
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		s.performOperation(op, hub.TaskResult{ID: "first"}, "input", func() hub.TaskResult { close(started); <-release; return hub.TaskResult{ID: "first", Result: "ok"} })
	}()
	<-started
	retryDone := make(chan struct{})
	go func() {
		defer close(retryDone)
		s.performOperation(op, hub.TaskResult{ID: "retry"}, "input", func() hub.TaskResult { t.Error("duplicate executed"); return hub.TaskResult{} })
	}()
	select {
	case <-retryDone:
		t.Fatal("retry finalized before active operation")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-done
	select {
	case <-retryDone:
	case <-time.After(3 * time.Second):
		t.Fatal("retry did not finish")
	}
}

func TestSameJobDuplicateDoesNotOverwriteOriginalReceipt(t *testing.T) {
	dir := t.TempDir()
	op := strings.Repeat("a", 64)
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), ReplayWindow: time.Minute})
	defer s.Close()
	started, release, first, second := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(first)
		s.performOperation(op, hub.TaskResult{ID: "job"}, "payload", func() hub.TaskResult { close(started); <-release; return hub.TaskResult{ID: "job", Result: "original"} })
	}()
	<-started
	go func() {
		defer close(second)
		s.performOperation(op, hub.TaskResult{ID: "job"}, "payload", func() hub.TaskResult { t.Error("duplicate executed"); return hub.TaskResult{} })
	}()
	close(release)
	<-first
	<-second
	data, err := os.ReadFile(filepath.Join(s.cfg.OutboxDir, "job.json"))
	if err != nil || !strings.Contains(string(data), "original") {
		t.Fatal("original receipt lost", err)
	}
}

func TestJournalBoundsUnacknowledgedReceipts(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), ReplayWindow: time.Nanosecond})
	defer s.Close()
	op := strings.Repeat("1", 64)
	count := 0
	for i := 0; i < operationSlots+1; i++ {
		s.performOperation(op, hub.TaskResult{ID: fmt.Sprintf("job-%d", i)}, "input", func() hub.TaskResult { count++; return hub.TaskResult{ID: fmt.Sprintf("job-%d", i), Result: "ok"} })
	}
	if count > operationSlots {
		t.Fatal("unacknowledged receipts exceeded journal capacity", count)
	}
}

func TestOfflineDuplicateFloodBoundedAndRecovers(t *testing.T) {
	dir := t.TempDir()
	var online atomic.Bool
	var delivered atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online.Load() {
			w.WriteHeader(503)
			return
		}
		delivered.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	cfg := Config{Name: "mac", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: srv.URL, ReplayWindow: time.Minute, OutboxBackoffBase: time.Nanosecond, OutboxBackoffCap: time.Nanosecond}
	s := New(cfg)
	op := strings.Repeat("2", 64)
	count := 0
	s.performOperation(op, hub.TaskResult{ID: "original"}, "payload", func() hub.TaskResult { count++; return hub.TaskResult{ID: "original", Result: "ok"} })
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < 400; i++ {
		payload := "payload"
		if i%2 != 0 {
			payload = "conflict"
		}
		s.performOperation(op, hub.TaskResult{ID: fmt.Sprintf("dup-%03d", i)}, payload, func() hub.TaskResult { t.Fatal("duplicate effect"); return hub.TaskResult{} })
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc+32<<20 {
		t.Fatalf("retained memory grew by %d bytes", after.HeapAlloc-before.HeapAlloc)
	}
	if count != 1 {
		t.Fatal(count)
	}
	replayDir := filepath.Join(cfg.OutboxDir, ".replay")
	entries, err := os.ReadDir(replayDir)
	if err != nil {
		t.Fatal(err)
	}
	var size int64
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		size += info.Size()
	}
	if len(entries) > duplicateOutboxLimit+1 || size > int64(duplicateOutboxLimit*(replayBytes+1024)) {
		t.Fatalf("unbounded replay files=%d bytes=%d", len(entries), size)
	}
	if _, err := os.Stat(filepath.Join(cfg.OutboxDir, "original.json")); err != nil {
		t.Fatal("original receipt lost", err)
	}
	s.performOperation(strings.Repeat("4", 64), hub.TaskResult{ID: "independent"}, "payload", func() hub.TaskResult { return hub.TaskResult{ID: "independent", Result: "ok"} })
	if _, err := os.Stat(filepath.Join(cfg.OutboxDir, "independent.json")); err != nil {
		t.Fatal("independent work blocked", err)
	}
	s.Close()
	next := New(cfg)
	defer next.Close()
	online.Store(true)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".retry") {
			_ = os.Remove(filepath.Join(replayDir, e.Name()))
		}
	}
	_ = os.Remove(retryPath(filepath.Join(cfg.OutboxDir, "original.json")))
	_ = os.Remove(retryPath(filepath.Join(cfg.OutboxDir, "independent.json")))
	next.flushOutbox(context.Background())
	if _, err := os.Stat(filepath.Join(cfg.OutboxDir, "original.json")); !os.IsNotExist(err) {
		t.Fatal("original was not acknowledged", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.OutboxDir, "independent.json")); !os.IsNotExist(err) {
		t.Fatal("independent receipt not acknowledged", err)
	}
	if delivered.Load() < 2 {
		t.Fatal("no delivery after reconnect", delivered.Load())
	}
}

func TestDurableFloodDoesNotGrowCallbackGoroutines(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{Name: "mac", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	op := strings.Repeat("f", 64)
	release := make(chan struct{})
	started := make(chan struct{})
	_, err := s.startOperationDispatch(context.Background(), op, "first", true, func(ctx context.Context) {
		s.performOperationContext(ctx, op, hub.TaskResult{ID: "first"}, "payload", func() hub.TaskResult { close(started); <-release; return hub.TaskResult{ID: "first"} })
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	baseline := runtime.NumGoroutine()
	for i := 0; i < 1000; i++ {
		_, _ = s.startOperationDispatch(context.Background(), op, fmt.Sprintf("retry-%d", i), true, func(ctx context.Context) {
			s.performOperationContext(ctx, op, hub.TaskResult{ID: "unused"}, "payload", func() hub.TaskResult { return hub.TaskResult{} })
		})
	}
	time.Sleep(100 * time.Millisecond)
	growth := runtime.NumGoroutine() - baseline
	close(release)
	s.StopCallbacks()
	if growth > 64 {
		t.Fatalf("unbounded blocked duplicate callbacks: %d", growth)
	}
}

func TestOperationExpiresAfterAcknowledgedReplayWindow(t *testing.T) {
	dir := t.TempDir()
	op := strings.Repeat("7", 64)
	index := sha256.Sum256([]byte(op))[0]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"ok":true}`)) }))
	defer srv.Close()
	s := New(Config{Name: "mac", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: srv.URL, ReplayWindow: time.Minute})
	defer s.Close()
	count := 0
	s.performOperation(op, hub.TaskResult{ID: "first"}, "input", func() hub.TaskResult { count++; return hub.TaskResult{ID: "first", Result: "ok"} })
	if err := s.pruneOperations(index, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.performOperation(op, hub.TaskResult{ID: "next"}, "input", func() hub.TaskResult { count++; return hub.TaskResult{ID: "next", Result: "ok"} })
	if count != 2 {
		t.Fatalf("expired confirmed key not reclaimed: %d", count)
	}
}

func TestOperationCrashAfterReceiptBeforeCommit(t *testing.T) {
	dir := t.TempDir()
	op := strings.Repeat("6", 64)
	index := sha256.Sum256([]byte(op))[0]
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), ReplayWindow: time.Minute})
	defer s.Close()
	out := hub.TaskResult{ID: "job", OperationID: op, Result: "original", Process: &hub.LaunchProcess{PID: 321, StartedAt: 456}}
	if err := s.storeOutbox(out); err != nil {
		t.Fatal(err)
	}
	if err := s.operationShard(index, true, func(_ string, b *operationShard) (bool, error) {
		b.Slots[0] = operationRecord{Key: op, Job: out.ID}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.pruneOperations(index, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.operationShard(index, false, func(_ string, b *operationShard) (bool, error) {
		var replay hub.TaskResult
		if json.Unmarshal(b.Slots[0].Receipt, &replay) != nil || replay.Process == nil || replay.Process.PID != 321 || replay.Result != "original" {
			t.Fatal("failed to reconcile receipt", replay)
		}
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOperationReceiptKeepsRetryingAfterHubNotFound(t *testing.T) {
	dir := t.TempDir()
	online := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	s := New(Config{Name: "mac", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: srv.URL, OutboxBackoffBase: time.Nanosecond, OutboxBackoffCap: time.Nanosecond})
	defer s.Close()
	op := strings.Repeat("8", 64)
	s.performOperation(op, hub.TaskResult{ID: "job"}, "input", func() hub.TaskResult { return hub.TaskResult{ID: "job", Result: "ok"} })
	for i := 0; i < 7; i++ {
		_ = os.Remove(retryPath(filepath.Join(s.cfg.OutboxDir, "job.json")))
		s.sendOutbox(context.Background(), "job")
	}
	if _, err := os.Stat(filepath.Join(s.cfg.OutboxDir, "job.json")); err != nil {
		t.Fatal("receipt stopped retrying", err)
	}
	online = true
	_ = os.Remove(retryPath(filepath.Join(s.cfg.OutboxDir, "job.json")))
	s.sendOutbox(context.Background(), "job")
	if _, err := os.Stat(filepath.Join(s.cfg.OutboxDir, "job.json")); !os.IsNotExist(err) {
		t.Fatal("receipt not acknowledged", err)
	}
}

func TestExecutorRenameDoesNotSplitOperation(t *testing.T) {
	dir := t.TempDir()
	op := strings.Repeat("3", 64)
	cfg := Config{Name: "old", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), ReplayWindow: time.Minute}
	s := New(cfg)
	count := 0
	s.performOperation(op, hub.TaskResult{ID: "first"}, "input", func() hub.TaskResult { count++; return hub.TaskResult{ID: "first", Result: "ok"} })
	s.Close()
	cfg.Name = "renamed"
	next := New(cfg)
	defer next.Close()
	next.performOperation(op, hub.TaskResult{ID: "second"}, "input", func() hub.TaskResult { count++; return hub.TaskResult{ID: "second"} })
	if count != 1 {
		t.Fatal("renaming executor split operation", count)
	}
}

func TestOperationReplayAfterReconnect(t *testing.T) {
	dir := t.TempDir()
	op := strings.Repeat("a", 64)
	index := sha256.Sum256([]byte(op))[0]
	var online atomic.Bool
	got := make(chan hub.TaskResult, 12)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out hub.TaskResult
		if !strings.HasSuffix(r.URL.Path, "/result") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if json.NewDecoder(r.Body).Decode(&out) != nil {
			w.WriteHeader(400)
			return
		}
		if !online.Load() {
			w.WriteHeader(503)
			return
		}
		got <- out
		_ = json.NewEncoder(w).Encode(map[string]any{"id": out.ID, "ok": true})
	}))
	defer server.Close()
	cfg := Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: server.URL, ReplayWindow: time.Minute, OutboxBackoffBase: time.Millisecond}
	s := New(cfg)
	defer s.Close()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		s.performOperation(op, hub.TaskResult{ID: "first"}, "input", func() hub.TaskResult {
			close(started)
			<-release
			return hub.TaskResult{ID: "first", Result: "ok", Process: &hub.LaunchProcess{PID: 123, StartedAt: 456}}
		})
	}()
	<-started
	if err := s.pruneOperations(index, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	refuse := func() hub.TaskResult { t.Fatal("duplicate ran"); return hub.TaskResult{} }
	busyDone := make(chan struct{})
	go func() { defer close(busyDone); s.performOperation(op, hub.TaskResult{ID: "busy"}, "input", refuse) }()
	s.performOperation(strings.Repeat("b", 64), hub.TaskResult{ID: "other"}, "input", func() hub.TaskResult { return hub.TaskResult{ID: "other", Result: "ok"} })
	close(release)
	<-done
	<-busyDone
	next := New(cfg)
	defer next.Close()
	next.performOperation(op, hub.TaskResult{ID: "conflict"}, "different", refuse)
	next.performOperation(op, hub.TaskResult{ID: "retry"}, "input", refuse)
	if err := next.pruneOperations(index, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	online.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	go func() { defer close(stopped); next.outboxLoop(ctx) }()
	defer func() { cancel(); <-stopped }()
	seen := map[string]hub.TaskResult{}
	for len(seen) < 5 {
		select {
		case r := <-got:
			seen[r.ID] = r
		case <-ctx.Done():
			t.Fatalf("missing persisted delivery: %v", seen)
		}
	}
	for _, id := range []string{"first", "retry"} {
		r := seen[id]
		if r.Process == nil || r.Process.PID != 123 || r.Process.StartedAt != 456 || r.Result != "ok" {
			t.Fatalf("lost original process: %+v", r)
		}
	}
	if seen["conflict"].Error.(map[string]any)["code"] != "idempotency_conflict" || seen["busy"].Result != "ok" || seen["other"].Result != "ok" {
		t.Fatal(seen)
	}
}

func TestOperationPruneWaitsUntilExecutionFinishes(t *testing.T) {
	dir := t.TempDir()
	op := strings.Repeat("c", 64)
	index := sha256.Sum256([]byte(op))[0]
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), ReplayWindow: time.Minute})
	defer s.Close()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		s.performOperation(op, hub.TaskResult{ID: "first"}, "input", func() hub.TaskResult { close(entered); <-release; return hub.TaskResult{ID: "first", Result: "ok"} })
	}()
	<-entered
	if err := s.pruneOperations(index, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	doneRetry := make(chan struct{})
	go func() {
		defer close(doneRetry)
		s.performOperation(op, hub.TaskResult{ID: "second"}, "input", func() hub.TaskResult { t.Error("concurrent duplicate"); return hub.TaskResult{} })
	}()
	close(release)
	<-done
	<-doneRetry
}

func TestOperationClaimWithoutOutboxReleasesDispatchAfterUnknownACK(t *testing.T) {
	dir := t.TempDir()
	op := strings.Repeat("d", 64)
	index := sha256.Sum256([]byte(op))[0]
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	id := timedTestIDs(17, time.Now(), 1)[0]
	if seen, err := s.updateDispatch(id, time.Now(), false); err != nil || seen {
		t.Fatal(seen, err)
	}
	key := sha256.Sum256([]byte(id))
	if err := s.operationShard(index, true, func(_ string, b *operationShard) (bool, error) {
		b.Slots[0] = operationRecord{Key: op, Job: id}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.pruneOperations(index, time.Now()); err != nil {
		t.Fatal(err)
	}
	err := s.withDispatchBucket(key[0], false, func(b *dispatchBucket) (bool, error) {
		if expiry, ok := b.Claims[fmt.Sprintf("%x", key)]; !ok || expiry != 0 {
			t.Fatal("unacknowledged dispatch not retained")
		}
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ackDispatch(id); err != nil {
		t.Fatal(err)
	}
	err = s.withDispatchBucket(key[0], false, func(b *dispatchBucket) (bool, error) {
		if expiry, ok := b.Claims[fmt.Sprintf("%x", key)]; ok && expiry == 0 {
			t.Fatal("unresolved exact claim retained")
		}
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
