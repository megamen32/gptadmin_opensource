package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// A power cut can keep the finished index of a command without its result.
// Recovery must then write both again and not trust the index.
func TestRecoveryRewritesHistoryWithoutResult(t *testing.T) {
	s := New(Config{Name: "local", IdentityDir: t.TempDir(), OutboxDir: filepath.Join(t.TempDir(), "outbox")})
	defer s.Close()
	row := hub.HistoryRow{ID: "job", Scope: "scope", Created: 1}
	if err := s.saveHistory(row, hub.TaskResult{ID: "job", Result: "lost"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.historyDir(), "job.result")); err != nil {
		t.Fatal(err)
	}
	s.recoverHistory(hub.TaskResult{ID: "job"}, "recovered")
	var out hub.TaskResult
	if err := s.readHistoryFile("job.result", &out); err != nil || out.Result != "recovered" || !s.historyComplete("job") {
		t.Fatalf("history was not recovered: %+v %v", out, err)
	}
}

func TestDurableFilesArePublishedTogether(t *testing.T) {
	dir := t.TempDir()
	if err := writeDurableFiles(dir, durableFile{"a", []byte("1")}, durableFile{"b", []byte("2")}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"a": "1", "b": "2"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	// The first name cannot be replaced, so the second must not appear either.
	if err := os.Mkdir(filepath.Join(dir, "taken"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeDurableFiles(dir, durableFile{"taken", []byte("1")}, durableFile{"later", []byte("2")}); err == nil {
		t.Fatal("a failed write was reported as durable")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 3 {
		t.Fatalf("a failed write left files behind: %v", entries)
	}
}
