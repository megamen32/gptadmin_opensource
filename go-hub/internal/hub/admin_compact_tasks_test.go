package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func compactJobsHTTP(t *testing.T, s *Server, query string) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/admin/api/jobs?view=compact&"+query, nil)
	r.Header.Set("Authorization", "Bearer compact-admin")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("jobs HTTP %d: %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["schema"] != "gptadmin.jobs/v2" {
		t.Fatalf("compact metadata contract missing: keys=%v", sortedOAuthKeys(out))
	}
	return out
}
func compactJobItems(t *testing.T, out map[string]any) []any {
	t.Helper()
	rows, ok := out["tasks"].([]any)
	if !ok {
		t.Fatalf("tasks absent: %v", sortedOAuthKeys(out))
	}
	return rows
}
func seedCompactTasks(t *testing.T, s *Server, jobs ...*shellJob) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(jobs))
	for _, j := range jobs {
		s.shellJobs[j.ID] = j
		ids = append(ids, j.ID)
	}
	if err := s.saveTaskStateLocked(ids...); err != nil {
		t.Fatal(err)
	}
}
func TestAdminCompactTasksDurableCallerAndLosslessDetail(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{CtlToken: "compact-admin", ConfigDir: dir})
	now := nowFloat()
	records := make([]any, 512)
	for i := range records {
		records[i] = fmt.Sprintf("PAYLOAD_ONLY_IN_DETAIL_%04d_%s", i, strings.Repeat("x", 256))
	}
	fullResult := map[string]any{"records": records}
	seedCompactTasks(t, s, &shellJob{ID: "compact-result", Server: "fixture", ReceiptTarget: "mcp:shell:fixture:one",
		ToolName: "mcp_call", Status: "completed", CreatedAt: now - 5, StartedAt: now - 4, DoneAt: now - 1,
		Caller: &taskCaller{ClientID: "durable-client", Subject: "operator-subject", ProfileID: "profile-one", ProfileVersion: 7},
		Result: fullResult, Arguments: map[string]any{"argv": []string{"PRIVATE_ARGV"}}})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = New(Config{CtlToken: "compact-admin", ConfigDir: dir})
	defer s.Close()
	out := compactJobsHTTP(t, s, "client_id=durable-client&target="+url.QueryEscape("mcp:shell:fixture:one"))
	rows := compactJobItems(t, out)
	if len(rows) != 1 {
		t.Fatalf("durable caller/child filter lost: %d", len(rows))
	}
	row := mapValue(rows[0])
	caller := mapValue(row["caller"])
	if caller["client_id"] != "durable-client" || caller["profile_id"] != "profile-one" || row["target"] != "mcp:shell:fixture:one" {
		t.Fatalf("attribution missing: %v", row)
	}
	raw, _ := json.Marshal(out)
	for _, forbidden := range []string{"PAYLOAD_ONLY_IN_DETAIL", "PRIVATE_ARGV", "arguments_preview", "result_preview", "error_preview", "\"command\"", "\"argv\"", "\"stdout\""} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("list leaked or serialized task payload: %s", forbidden)
		}
	}
	if len(raw) > 6000 {
		t.Fatalf("single metadata row unexpectedly large: %d", len(raw))
	}
	r := httptest.NewRequest("GET", "/admin/api/tasks/compact-result", nil)
	r.Header.Set("Authorization", "Bearer compact-admin")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var detail map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	restored := mapValue(mapValue(mapValue(mapValue(detail["result"])["structuredContent"])["response"])["structuredContent"])["result"]
	expectedJSON, _ := json.Marshal(fullResult)
	restoredJSON, _ := json.Marshal(restored)
	if w.Code != 200 || string(restoredJSON) != string(expectedJSON) {
		t.Fatalf("detail lost original output: HTTP %d, bytes %d", w.Code, w.Body.Len())
	}
}
func TestAdminCompactTasksUncappedActiveAndQueuedCoverage(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	now := nowFloat()
	jobs := []*shellJob{}
	for i := 0; i < 251; i++ {
		jobs = append(jobs, &shellJob{ID: fmt.Sprintf("active-%03d", i), Server: "fixture", ToolName: "shell_exec", Status: "running", CreatedAt: now - 10000 - float64(i), StartedAt: now - 9999 - float64(i)})
	}
	for i := 0; i < 301; i++ {
		jobs = append(jobs, &shellJob{ID: fmt.Sprintf("done-%03d", i), Server: "fixture", ToolName: "shell_exec", Status: "completed", CreatedAt: now - 500 + float64(i), StartedAt: now - 499 + float64(i), DoneAt: now - 498 + float64(i)})
	}
	jobs = append(jobs, &shellJob{ID: "still-queued", Server: "fixture", ToolName: "shell_exec", Status: "queued", CreatedAt: now - 20000})
	seedCompactTasks(t, s, jobs...)
	seen := map[string]bool{}
	cursor := ""
	for page := 0; page < 6; page++ {
		out := compactJobsHTTP(t, s, "bucket=active&limit=75&cursor="+url.QueryEscape(cursor))
		if out["total"] != float64(251) {
			t.Fatalf("active tasks hidden behind recent history: %v", out["total"])
		}
		for _, v := range compactJobItems(t, out) {
			row := mapValue(v)
			id := firstString(row, "job_id")
			if seen[id] {
				t.Fatalf("duplicate task %s", id)
			}
			seen[id] = true
		}
		if out["complete"] == true {
			break
		}
		cursor = firstString(out, "next_cursor")
		if cursor == "" {
			t.Fatal("truncated active page has no cursor")
		}
	}
	if len(seen) != 251 {
		t.Fatalf("active tasks truncated: %d", len(seen))
	}
	out := compactJobsHTTP(t, s, "bucket=queued&limit=20")
	rows := compactJobItems(t, out)
	if len(rows) != 1 {
		t.Fatalf("queued list: %d", len(rows))
	}
	row := mapValue(rows[0])
	if row["started_at"] != nil || row["duration_ms"] != nil {
		t.Fatalf("queued task incorrectly has execution duration: %v", row)
	}
	coverage := mapValue(out["coverage"])
	if mapValue(coverage["active"])["total"] != float64(251) || mapValue(coverage["history"])["total"] != float64(301) || mapValue(coverage["queued"])["total"] != float64(1) {
		t.Fatalf("coverage must be independent of page: %v", coverage)
	}
}
func TestAdminCompactTasksStableCursorAndExactFilters(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	now := nowFloat()
	for i := 0; i < 5; i++ {
		seedCompactTasks(t, s, &shellJob{ID: fmt.Sprintf("old-%d", i), Server: "fixture", Status: "completed", CreatedAt: now - 10 - float64(i), DoneAt: now - 1, Caller: &taskCaller{ClientID: "one"}})
	}
	seedCompactTasks(t, s, &shellJob{ID: "different-client", Server: "fixture", Status: "completed", CreatedAt: now - 2, DoneAt: now - 1, Caller: &taskCaller{ClientID: "two"}})
	first := compactJobsHTTP(t, s, "client_id=one&limit=2")
	seedCompactTasks(t, s, &shellJob{ID: "inserted-between-pages", Server: "fixture", Status: "completed", CreatedAt: now, DoneAt: now + 1, Caller: &taskCaller{ClientID: "one"}})
	second := compactJobsHTTP(t, s, "client_id=one&limit=2&cursor="+url.QueryEscape(firstString(first, "next_cursor")))
	a, b := compactJobItems(t, first), compactJobItems(t, second)
	if len(a) != 2 || len(b) != 2 {
		t.Fatal("pagination returned wrong page size")
	}
	if firstString(mapValue(a[0]), "job_id") != "old-0" || firstString(mapValue(b[0]), "job_id") != "old-2" {
		t.Fatalf("insert shifted task cursor: %v / %v", a, b)
	}
	exact := compactJobsHTTP(t, s, "target=shell%3Afi&limit=20")
	if exact["total"] != float64(0) {
		t.Fatal("target filter used a prefix instead of exact identity")
	}
}
func TestAdminCompactTasksValidation(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	for _, q := range []string{"cursor=bad", "limit=201", "bucket=incorrect", "status=incorrect", "offset=20"} {
		r := httptest.NewRequest("GET", "/admin/api/jobs?view=compact&"+q, nil)
		r.Header.Set("Authorization", "Bearer compact-admin")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != 400 {
			t.Errorf("%s HTTP=%d want400", q, w.Code)
		}
	}
	r := httptest.NewRequest("GET", "/admin/api/jobs?view=compact", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("unauthenticated metadata HTTP=%d", w.Code)
	}
}
