package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/logrotate"
)

func TestAuditFileIsBoundedAndRecentHistoryStays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	var block strings.Builder
	n := 0
	for size := 0; size < auditSegmentBytes+(1<<20); size += block.Len() {
		block.Reset()
		for block.Len() < 1<<20 {
			fmt.Fprintf(&block, "{\"time\":\"2026-10-14T00:00:00Z\",\"name\":\"old-%07d\",\"fields\":{\"detail\":\"%s\"}}\n", n, strings.Repeat("d", 200))
			n++
		}
		f.WriteString(block.String())
	}
	f.Close()
	s := New(Config{AuditStateFile: path})
	defer s.Close()
	recent := func() string {
		w := httptest.NewRecorder()
		s.adminAudit(w, httptest.NewRequest("GET", "/admin/api/audit?limit=500", nil))
		var page struct {
			Events []auditEvent `json:"events"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("audit: %d %.200s", w.Code, w.Body)
		}
		var names []string
		for _, event := range page.Events {
			names = append(names, event.Name)
		}
		return strings.Join(names, " ")
	}
	before := recent()
	if !strings.Contains(before, fmt.Sprintf("old-%07d", n-1)) {
		t.Fatalf("no recent history: %.200s", before)
	}
	now := time.Now()
	if err := s.rotateAudit(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if after := recent(); after != before {
		t.Fatalf("recent history changed:\n%.200s\n%.200s", before, after)
	}
	if info, _ := os.Stat(path); info.Size() > auditHistoryReadBytes+(1<<20) {
		t.Fatalf("still %d bytes", info.Size())
	}
	s.mu.Lock()
	s.addAuditLocked("written-after", nil)
	s.mu.Unlock()
	if err := logrotate.Compact(context.Background(), path, now.Add(time.Hour), 500<<20, 0); err != nil {
		t.Fatal(err)
	}
	if aside, packed := logrotate.Files(path); len(aside) != 0 || len(packed) == 0 || logrotate.Bytes(path) > 8<<20 {
		t.Fatalf("aside=%v packed=%v bytes=%d", aside, packed, logrotate.Bytes(path))
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "written-after") {
		t.Fatal("event written after the rotation is lost")
	}
}
