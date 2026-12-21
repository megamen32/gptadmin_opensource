package hub

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func compactCancelHTTP(s *Server, id string, revision int64, confirm bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/admin/api/tasks/"+id+"/cancel", strings.NewReader(fmt.Sprintf("{\"expected_revision\":%d,\"confirm\":%t}", revision, confirm)))
	r.Header.Set("Authorization", "Bearer compact-admin")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}
func TestAdminCancelBeforeExecutorAcceptsRoute(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	id := "t1_1234567890_0123456789abcdef" + historySuffix("fixture")
	seedCompactTasks(t, s, &shellJob{ID: id, Server: "fixture", ToolName: "shell_exec", Status: "queued", CreatedAt: nowFloat()})
	row := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "task_id="+id))[0])
	w := compactCancelHTTP(s, id, int64(row["revision"].(float64)), true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"cancelled"`) {
		t.Fatalf("cancel before dispatch: HTTP %d %s", w.Code, w.Body.String())
	}
	rows := compactJobItems(t, compactJobsHTTP(t, s, "task_id="+id))
	if len(rows) != 1 || mapValue(rows[0])["status"] != "cancelled" {
		t.Fatalf("cancelled route disappeared: %v", rows)
	}
}

func TestAdminConditionalTaskCancellation(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{CtlToken: "compact-admin", ConfigDir: dir})
	now := nowFloat()
	seedCompactTasks(t, s, &shellJob{ID: "cancel-fixture", Server: "fixture", ToolName: "shell_exec", Status: "running", CreatedAt: now - 5, StartedAt: now - 4})
	row := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "bucket=active"))[0])
	revision := int64(row["revision"].(float64))
	if revision < 1 {
		t.Fatal("task revision is missing")
	}
	stale := compactCancelHTTP(s, "cancel-fixture", revision+1, true)
	if stale.Code != 412 {
		t.Fatalf("stale cancellation HTTP=%d body=%s", stale.Code, stale.Body.String())
	}
	if s.shellJobs["cancel-fixture"].Status != "running" {
		t.Fatal("stale request cancelled a changed task")
	}
	invalid := compactCancelHTTP(s, "cancel-fixture", revision, false)
	if invalid.Code != 400 {
		t.Fatalf("unconfirmed cancel HTTP=%d", invalid.Code)
	}
	applied := compactCancelHTTP(s, "cancel-fixture", revision, true)
	if applied.Code != 202 {
		t.Fatalf("cancel request HTTP=%d body=%s", applied.Code, applied.Body.String())
	}
	pending := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "bucket=active"))[0])
	if pending["status"] != "cancel_requested" || mapValue(pending["cancel"])["state"] != "requested" || pending["completed_at"] != nil {
		t.Fatalf("UI claimed stopped before executor ack: %v", pending)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = New(Config{CtlToken: "compact-admin", ConfigDir: dir})
	defer s.Close()
	pending = mapValue(compactJobItems(t, compactJobsHTTP(t, s, "bucket=active"))[0])
	if pending["status"] != "cancel_requested" {
		t.Fatalf("pending cancellation lost on restart: %v", pending)
	}
	s.mu.Lock()
	err := s.acknowledgeTaskControlLocked("fixture", "cancel-fixture")
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	history := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "bucket=history"))[0])
	if history["status"] != "cancelled" || mapValue(history["cancel"])["state"] != "acknowledged" {
		t.Fatalf("executor ack not reflected: %v", history)
	}
	if mapValue(history["cancel"])["supported"] != false {
		t.Fatal("terminal task still offers cancellation")
	}
}
func TestAdminConditionalQueuedCancelAndAccess(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	seedCompactTasks(t, s, &shellJob{ID: "queued-fixture", Server: "fixture", ToolName: "shell_exec", Status: "queued", CreatedAt: nowFloat()})
	row := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "bucket=queued"))[0])
	w := compactCancelHTTP(s, "queued-fixture", int64(row["revision"].(float64)), true)
	if w.Code != 200 {
		t.Fatalf("queued cancel HTTP=%d body=%s", w.Code, w.Body.String())
	}
	row = mapValue(compactJobItems(t, compactJobsHTTP(t, s, "bucket=history"))[0])
	if mapValue(row["cancel"])["state"] != "cancelled_before_start" {
		t.Fatalf("queued cancellation invented execution: %v", row)
	}
	r := httptest.NewRequest("POST", "/admin/api/tasks/queued-fixture/cancel", strings.NewReader("{\"confirm\":true,\"expected_revision\":1}"))
	denied := httptest.NewRecorder()
	s.Handler().ServeHTTP(denied, r)
	if denied.Code != 401 {
		t.Fatalf("anonymous cancellation HTTP=%d", denied.Code)
	}
}

func TestAdminConditionalTaskCancellationAcrossStoreConnections(t *testing.T) {
	dir := t.TempDir()
	first := New(Config{CtlToken: "compact-admin", ConfigDir: dir})
	defer first.Close()
	for i := 0; i < 16; i++ {
		seedCompactTasks(t, first, &shellJob{ID: fmt.Sprintf("concurrent-%d", i), Server: "fixture", ToolName: "shell_exec", Status: "running", CreatedAt: nowFloat() - 3, StartedAt: nowFloat() - 2})
	}
	second := New(Config{CtlToken: "compact-admin", ConfigDir: dir})
	defer second.Close()
	for i := 0; i < 16; i++ {
		id := fmt.Sprintf("concurrent-%d", i)
		rows := compactJobItems(t, compactJobsHTTP(t, first, "task_id="+id))
		if len(rows) != 1 {
			t.Fatalf("missing test task %s", id)
		}
		revision := int64(mapValue(rows[0])["revision"].(float64))
		start := make(chan struct{})
		results := make(chan *httptest.ResponseRecorder, 2)
		for _, server := range []*Server{first, second} {
			go func(s *Server) { <-start; results <- compactCancelHTTP(s, id, revision, true) }(server)
		}
		close(start)
		counts := map[int]int{}
		var bodies []string
		for range 2 {
			result := <-results
			counts[result.Code]++
			bodies = append(bodies, result.Body.String())
		}
		if counts[202] != 1 || counts[412] != 1 {
			t.Errorf("two independent ledger writers: statuses=%v bodies=%v", counts, bodies)
		}
	}
}
func TestAdminConditionalCancellationCompletionTimeIsExecutorAcknowledgement(t *testing.T) {
	cfg := Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()}
	s := New(cfg)
	defer func() { s.Close() }()
	seedCompactTasks(t, s, &shellJob{ID: "ack-time", Server: "fixture", ToolName: "shell_exec", Status: "running", CreatedAt: nowFloat() - 4, StartedAt: nowFloat() - 3})
	row := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "task_id=ack-time"))[0])
	if w := compactCancelHTTP(s, "ack-time", int64(row["revision"].(float64)), true); w.Code != 202 {
		t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
	}
	ackStarted := nowFloat()
	s.mu.Lock()
	err := s.acknowledgeTaskControlLocked("fixture", "ack-time")
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	row = mapValue(compactJobItems(t, compactJobsHTTP(t, s, "task_id=ack-time"))[0])
	completed, ok := row["completed_at"].(float64)
	if !ok || completed < ackStarted {
		t.Fatalf("completed_at must describe executor acknowledgement, not the earlier request: completed=%v acknowledgement_started=%v row=%v", row["completed_at"], ackStarted, row)
	}
	revision := row["revision"]
	s.mu.Lock()
	err = s.acknowledgeTaskControlLocked("fixture", "ack-time")
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	duplicate := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "task_id=ack-time"))[0])
	if duplicate["completed_at"] != completed || duplicate["revision"] != revision {
		t.Fatalf("duplicate acknowledgement changed receipt: %v", duplicate)
	}
	s.Close()
	s = New(cfg)
	restored := mapValue(compactJobItems(t, compactJobsHTTP(t, s, "task_id=ack-time"))[0])
	if restored["completed_at"] != completed || firstString(restored, "status") != "cancelled" {
		t.Fatalf("acknowledgement did not survive restart: %v", restored)
	}

}
