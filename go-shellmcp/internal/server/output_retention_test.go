package server

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/audit"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/logrotate"
)

func settledExecutor(t *testing.T, limit int64) *Server {
	t.Helper()
	was := processStarted
	processStarted = time.Now().Add(-time.Hour)
	t.Cleanup(func() { processStarted = was })
	dir := t.TempDir()
	s := New(Config{IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), StorageLimitBytes: limit, SpoolRetention: 72 * time.Hour, DisableSelfUpdate: true})
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOutputFilesGoAfterTheirTerm(t *testing.T) {
	s := settledExecutor(t, 0)
	child := exec.Command(os.Args[0], "-test.run=^$")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	gone := child.Process.Pid
	now := time.Now()
	write := func(name string, size int, age time.Duration) string {
		t.Helper()
		if err := os.MkdirAll(s.cfg.SpillDir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(s.cfg.SpillDir, name)
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return name
	}
	name := func(n int) string { return fmt.Sprintf("%d-%d.stdout", n, gone) }
	want := map[string]bool{
		write(name(1), 1000, 100*time.Hour):                                               false, // past the full term
		write(name(2), 1000, 60*time.Hour):                                                true,  // small, within it
		write(name(3), 1<<20, 60*time.Hour):                                               false, // 1 MB is kept 18 hours
		write(name(4), 1<<20, 10*time.Hour):                                               true,
		write(name(5), 1000, 100*time.Hour):                                               true, // an undelivered receipt names it
		write(fmt.Sprintf("6-%d.stderr", os.Getppid()), 1000, 100*time.Hour):              true, // its process runs
		write("notes.txt", 1000, 1000*time.Hour):                                          true, // not ours
		write("7-x.stdout", 1000, 1000*time.Hour):                                         true,
		write(fmt.Sprintf("%d-%d.stdout", now.UnixNano(), os.Getpid()), 10, 99*time.Hour): false, // this process, closed
	}
	if err := s.storeOutbox(hub.TaskResult{ID: "pending", Result: map[string]any{"stdout": strings.Repeat("y", 200<<10), "stdout_path": filepath.Join(s.cfg.SpillDir, name(5))}}); err != nil {
		t.Fatal(err)
	}
	if err := s.pruneOutput(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	for name, kept := range want {
		if _, err := os.Stat(filepath.Join(s.cfg.SpillDir, name)); (err == nil) != kept {
			t.Errorf("%s: kept=%v, want %v", name, err == nil, kept)
		}
	}
}

// Before the Hub has sent the owner's limits nothing goes by the defaults.
func TestOutputWaitsForTheHubLimits(t *testing.T) {
	s := settledExecutor(t, 0)
	s.cfg.HubURL = "http://127.0.0.1:1"
	path := filepath.Join(s.cfg.SpillDir, "1-999999999.stdout")
	os.MkdirAll(s.cfg.SpillDir, 0o700)
	os.WriteFile(path, []byte("x"), 0o600)
	old := time.Now().Add(-100 * time.Hour)
	os.Chtimes(path, old, old)
	if err := s.pruneOutput(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("deleted by the default term", err)
	}
	s.applyHubRuntimeSettings(map[string]any{"spool_retention_hours": 720, "storage_max_mb": 500})
	if err := s.pruneOutput(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("deleted before the owner's term", err)
	}
	s.applyHubRuntimeSettings(map[string]any{"spool_retention_hours": 72})
	if err := s.pruneOutput(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("kept after the term", err)
	}
}

// The execution audit used to grow for ever and took the room of everything
// else. Commands keep writing to it, from this process and from their own.
func TestExecutionAuditStaysWithinItsShare(t *testing.T) {
	const limit = 20 << 20
	s := settledExecutor(t, limit)
	s.storageLimit.Store(limit)
	other, err := audit.New(s.cfg.AuditLog)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.EventDurable("before", nil); err != nil {
		t.Fatal(err)
	}
	noise := make([]byte, 0, 1<<20)
	for i := 0; len(noise) < 40<<20; i++ {
		noise = append(noise, fmt.Sprintf("{\"type\":\"execution_intent\",\"n\":%d,\"hash\":\"%016x%016x\"}\n", i, uint64(i)*0x9e3779b97f4a7c15, uint64(i)*0xd6e8feb86659fd93)...)
	}
	f, err := os.OpenFile(s.cfg.AuditLog, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(noise)
	f.Close()
	long := time.Now()
	if err := s.pruneAudit(context.Background(), long); err != nil {
		t.Fatal(err)
	}
	for _, l := range []*audit.Logger{s.auditLog, other} {
		if err := l.EventDurable("after", nil); err != nil {
			t.Fatalf("a command would be refused after the rotation: %v", err)
		}
	}
	other.Event("exec_end", nil)
	data, _ := os.ReadFile(s.cfg.AuditLog)
	if got := strings.Count(string(data), `"type":"after"`); got != 2 || !strings.Contains(string(data), "exec_end") {
		t.Fatalf("new file holds %d records: %.500s", got, data)
	}
	if err := logrotate.Compact(context.Background(), s.cfg.AuditLog, long.Add(time.Hour), auditRoom(limit), 0); err != nil {
		t.Fatal(err)
	}
	if kept := logrotate.Bytes(s.cfg.AuditLog); kept == 0 || kept > auditRoom(limit) {
		t.Fatalf("kept %d of %d", kept, auditRoom(limit))
	}
	use, err := s.measureStorage(context.Background())
	if err != nil || use.mandatory < logrotate.Bytes(s.cfg.AuditLog) {
		t.Fatalf("compressed audit is not counted: %+v %v", use, err)
	}
	if runtime.GOOS != "windows" {
		if result := s.runShell(context.Background(), shellRequestFromQueueJob(hub.QueueJob{Cmd: "printf ran"}, s.cfg.SpillDir)); result.ReturnCode != 0 || result.Stdout != "ran" {
			t.Fatalf("command after the rotation: %+v", result)
		}
	}
}
