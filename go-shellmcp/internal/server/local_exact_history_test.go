package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func TestDrainingExecutorReadsExactHistoryWithoutPolling(t *testing.T) {
	s := New(Config{Name: "exact-fixture", IdentityDir: t.TempDir(), OutboxDir: t.TempDir(), SpoolRetention: time.Hour})
	defer s.Close()
	if _, _, err := s.LocalIdentity(); err != nil {
		t.Fatal(err)
	}
	id := "existing-completed-job"
	row := hub.HistoryRow{ID: id, Scope: "original-caller", Created: float64(time.Now().Unix())}
	if err := s.saveHistory(row, hub.TaskResult{ID: id}); err != nil {
		t.Fatal(err)
	}
	s.SetQueueDraining(true)
	if s.beginQueuePoll() {
		t.Fatal("write drain left the executor queue open")
	}
	raw, err := s.ReadExactLocalHistory(id, row.Scope, nil)
	var rows []hub.HistoryRow
	if err != nil || json.Unmarshal(raw, &rows) != nil || len(rows) != 1 || rows[0].ID != id || rows[0].Done <= 0 {
		t.Fatalf("did not return original completed result: err=%v rows=%d", err, len(rows))
	}
	raw, err = s.ReadExactLocalHistory(id, "other-caller", nil)
	if err != nil || json.Unmarshal(raw, &rows) != nil || len(rows) != 0 {
		t.Fatal("foreign caller unexpectedly saw receipt")
	}
	var durable hub.HistoryRow
	if err := s.readHistoryFile(id+".meta", &durable); err != nil {
		t.Fatal(err)
	}
	expired := durable
	expired.Done = float64(time.Now().Add(-2 * time.Hour).Unix())
	if err := s.writeHistoryFile(id+".meta", expired); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadExactLocalHistory(id, row.Scope, nil); err == nil {
		t.Fatal("exact history ignored receipt expiry")
	}
	if err := s.writeHistoryFile(id+".meta", durable); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.historyDir(), id+".result")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadExactLocalHistory(id, row.Scope, nil); err == nil {
		t.Fatal("deleted receipt was recreated")
	}
	if _, err := s.ReadExactLocalHistory("", row.Scope, nil); err == nil {
		t.Fatal("in-process exact read allowed listing")
	}
}
