package hub

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Focused integration, real private journal/HTTP handler. Expected 2s/max20s.
// Detects eager startup decoding; cold history must remain readable on demand.
func TestAuditHistoryIsLazyAndPreservesRecentEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	row, _ := json.Marshal(auditEvent{Time: "2026-10-14T00:00:00Z", Name: "historical-event", Fields: map[string]any{"detail": "old receipt"}})
	if err := os.WriteFile(path, append(row, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{AuditStateFile: path})
	defer s.Close()
	for _, event := range s.audit {
		if event.Name == "historical-event" {
			t.Fatal("constructor eagerly decoded historical audit; load only on history request")
		}
	}
	s.mu.Lock()
	s.addAuditLocked("new-event", map[string]any{"detail": "new receipt"})
	s.mu.Unlock()
	before, _ := os.ReadFile(path)
	w := httptest.NewRecorder()
	s.adminAudit(w, httptest.NewRequest("GET", "/admin/api/audit", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "historical-event") || strings.Count(w.Body.String(), `"name":"new-event"`) != 1 {
		t.Fatalf("lazy history lost or duplicated receipt: %d %s", w.Code, w.Body.String())
	}
	after, _ := os.ReadFile(path)
	if sha256.Sum256(before) != sha256.Sum256(after) {
		t.Fatal("history read modified durable journal")
	}
}

// A broken old prefix must not be read on startup or scanned when requesting
// the recent tail. The incomplete final append is not a complete audit event.
func TestAuditHistoryReadsOnlyBoundedTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	// Sparse old prefix makes a whole-file read fail without allocating a fixture.
	if _, err := f.Seek(8<<20, 0); err != nil {
		t.Fatal(err)
	}
	f.WriteString("\n")
	for i := 0; i < 600; i++ {
		fmt.Fprintf(f, "{\"time\":\"2026-10-14T00:00:00Z\",\"name\":\"tail-%04d\"}\n", i)
	}
	f.WriteString(`{"incomplete":`)
	f.Close()
	s := New(Config{AuditStateFile: path})
	defer s.Close()
	w := httptest.NewRecorder()
	s.adminAudit(w, httptest.NewRequest("GET", "/admin/api/audit?limit=500", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "tail-0599") || strings.Contains(w.Body.String(), "tail-0099") {
		t.Fatalf("did not read bounded latest500 events: %d %.200s", w.Code, w.Body.String())
	}
}

// Fast unit, expected <1s/max10s. Dropped prefix references and oversized
// capacity must be released when the configured window shrinks.
func TestAuditMemoryReleasesDiscardedPrefix(t *testing.T) {
	backing := make([]auditEvent, 2000)
	for i := range backing {
		backing[i] = auditEvent{Name: fmt.Sprint(i), Fields: map[string]any{"payload": strings.Repeat("x", 1024)}}
	}
	s := &Server{audit: backing, settings: hubSettings{Values: map[string]any{"audit_max_events": 100}}}
	s.addAuditLocked("latest", nil)
	if len(s.audit) != 100 || cap(s.audit) > 200 || s.audit[99].Name != "latest" {
		t.Fatalf("unbounded audit window: len=%d cap=%d", len(s.audit), cap(s.audit))
	}
	if backing[0].Fields != nil {
		t.Fatal("discarded audit prefix still retains payload references")
	}
}

func TestAccessOperationsReadsOnlyBoundedTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(8<<20, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600; i++ {
		if _, err := fmt.Fprintf(f, "{\"time\":\"2026-10-14T00:00:00Z\",\"name\":\"shell_result\",\"fields\":{\"index\":%d}}\n", i); err != nil {
			t.Fatal(err)
		}
	}
	if err := json.NewEncoder(f).Encode(auditEvent{
		Time: "2026-10-14T00:00:01Z", Name: "access_operation",
		Fields: map[string]any{"operation_id": "bounded-operation", "actor": "fixture", "action": "GET", "target": "/admin/api/operations", "status": "completed"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"incomplete":`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	s := New(Config{AuditStateFile: path})
	defer s.Close()
	w := httptest.NewRecorder()
	s.adminOperations(w, httptest.NewRequest("GET", "/admin/api/operations", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "bounded-operation") || !strings.Contains(w.Body.String(), `"truncated":true`) {
		t.Fatalf("did not read bounded operations tail: %d %.300s", w.Code, w.Body.String())
	}
}

// A complete *page* of the bounded tail is not a complete time interval.
// This fixture puts a rare denial outside the event limit.
func TestAdminAuditBoundedWindowDoesNotCertifyZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(file)
	event := auditEvent{Time: "2026-12-10T10:00:00Z", Name: "tool_policy_decision",
		Fields: map[string]any{"client_id": "test-client", "policy_decision": "deny"}}
	if err := enc.Encode(event); err != nil {
		t.Fatal(err)
	}
	event.Fields["policy_decision"] = "allow"
	for i := 0; i < 5100; i++ {
		if err := enc.Encode(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	s := New(Config{ConfigDir: t.TempDir(), AuditStateFile: path})
	defer s.Close()
	w := httptest.NewRecorder()
	s.adminAudit(w, httptest.NewRequest("GET", "/admin/api/audit?recent=1&name=tool_policy_decision&limit=500", nil))
	var page struct {
		Events     []auditEvent `json:"events"`
		Status     string       `json:"status"`
		TotalExact bool         `json:"total_exact"`
		Coverage   struct {
			Complete bool   `json:"complete"`
			Reason   string `json:"reason_code"`
		} `json:"coverage"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
		t.Fatalf("audit page unavailable: %d", w.Code)
	}
	if page.Status != "partial" || page.TotalExact || page.Coverage.Complete || page.Coverage.Reason != "bounded_audit_window" || len(page.Events) != 500 {
		t.Fatalf("bounded history was not marked partial: status=%q exact=%v coverage=%+v events=%d", page.Status, page.TotalExact, page.Coverage, len(page.Events))
	}
	for _, event := range page.Events {
		if event.Fields["policy_decision"] == "deny" {
			t.Fatal("fixture's rare deny should be outside the bounded tail")
		}
	}
}
