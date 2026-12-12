package server

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestNarrowViewPublicContract(t *testing.T) {
	for _, tc := range []struct {
		name, content      string
		start, end, budget int
		raw                bool
		want               string
		count, last        int
		truncated          bool
		err                string
	}{
		{name: "crlf exact", content: "a\r\nb\r\n", start: 2, end: 2, raw: true, budget: 100, want: "b\r\n", count: 2, last: 2, truncated: true},
		{name: "last no newline", content: "a\nb", start: 2, end: 2, raw: true, budget: 100, want: "b", count: 2, last: 2, truncated: true},
		{name: "empty", content: "", start: 1, end: 1, raw: true, budget: 100, want: "", count: 0, last: 0},
		{name: "out of range", content: "a\n", start: 2, end: 2, budget: 100, err: "start_line 2 exceeds file line count 1"},
		{name: "default end", content: "a", start: 1, end: 0, budget: 100, want: "1:cd20|a", count: 1, last: 1},
		{name: "nul outside range", content: "a\n\x00", start: 1, end: 1, raw: true, budget: 100, err: "file_editor only edits text files (NUL byte found)"},
		{name: "long line", content: strings.Repeat("x", 100000) + "\ntail", start: 1, end: 1, raw: true, budget: 64, want: "", count: 2, last: 0, truncated: true},
		{name: "invalid utf8 retained", content: "a\xff\n", start: 1, end: 1, raw: true, budget: 100, want: "a\xff\n", count: 1, last: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "input")
			if err := os.WriteFile(p, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			s := New(Config{})
			defer s.Close()
			r, err := s.mcpFileEditor(map[string]any{"action": "view", "path": p, "start_line": tc.start, "end_line": tc.end, "max_bytes": tc.budget, "raw": tc.raw})
			if tc.err != "" {
				if err == nil || err.Error() != tc.err {
					t.Fatalf("error %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			m := r["structuredContent"].(map[string]any)
			key := "view"
			if tc.raw {
				key = "text"
			}
			if m[key] != tc.want || m["line_count"] != tc.count || (tc.count > 0 && m["end_line"] != tc.last) || m["truncated"] != tc.truncated {
				t.Fatalf("unexpected result %#v", m)
			}
		})
	}
}

func TestNarrowViewMatchesExistingContract(t *testing.T) {
	contents := []string{"", "\n", "\r\n", "a\r\nb\nc", "\n\nabc\n", "a\r\r\nb", strings.Repeat("x", 100000) + "\nshort", strings.Repeat("x", 32768), "a\xff\nb"}
	for _, content := range contents {
		p := filepath.Join(t.TempDir(), "input")
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		for _, start := range []int{-1, 1, 2, 3, 8} {
			for _, end := range []int{-1, 1, 2, 5} {
				for _, budget := range []int{1, 8, 32, 128} {
					for _, raw := range []bool{false, true} {
						name := fmt.Sprintf("start=%d/end=%d/budget=%d/raw=%t", start, end, budget, raw)
						s := New(Config{})
						got, err := s.mcpFileEditor(map[string]any{"action": "view", "path": p, "start_line": start, "end_line": end, "max_bytes": budget, "raw": raw})
						s.Close()
						want, werr := legacyViewForTest(p, content, start, end, budget, raw)
						if fmt.Sprint(err) != fmt.Sprint(werr) || !reflect.DeepEqual(got, want) {
							t.Fatalf("%q %s: got %#v %v, want %#v %v", content[:min(len(content), 30)], name, got, err, want, werr)
						}
					}
				}
			}
		}
	}
}

func legacyViewForTest(path, content string, start, end, budget int, raw bool) (map[string]any, error) {
	lines := logicalLines(content)
	if start <= 0 {
		start = 1
	}
	if start > len(lines) && len(lines) > 0 {
		return nil, fmt.Errorf("start_line %d exceeds file line count %d", start, len(lines))
	}
	if end <= 0 {
		end = start + 199
	}
	if end < start {
		return nil, fmt.Errorf("end_line must be >= start_line")
	}
	if end > len(lines) {
		end = len(lines)
	}
	if len(lines) == 0 {
		if raw {
			sum := sha256.Sum256([]byte(content))
			return mcpText("", map[string]any{"ok": true, "action": "view", "path": path, "text": "", "text_exact": true, "source_sha256": fmt.Sprintf("%x", sum), "bytes": 0, "file_bytes": 0, "line_count": 0, "line_ids": []string{}, "start_line": 1, "end_line": 0, "truncated": false}), nil
		}
		return mcpText("[empty file]", map[string]any{"ok": true, "action": "view", "path": path, "line_count": 0, "view": "[empty file]", "truncated": false}), nil
	}
	var b strings.Builder
	last := start - 1
	truncated := false
	for i := start; i <= end; i++ {
		line := fmt.Sprintf("%s|%s", lineID(i, lines[i-1]), lines[i-1])
		n := len(line)
		if b.Len() > 0 {
			n++
		}
		if b.Len()+n > budget {
			truncated = true
			break
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
		last = i
	}
	if last < end || end < len(lines) {
		truncated = true
	}
	if raw {
		rawLines := strings.SplitAfter(content, "\n")
		if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
			rawLines = rawLines[:len(rawLines)-1]
		}
		selected := ""
		ids := []string{}
		if last >= start {
			selected = strings.Join(rawLines[start-1:last], "")
			for i := start; i <= last; i++ {
				ids = append(ids, lineID(i, lines[i-1]))
			}
		}
		partial := truncated || start > 1
		sum := sha256.Sum256([]byte(content))
		m := map[string]any{"ok": true, "action": "view", "path": path, "text": selected, "text_exact": true, "source_sha256": fmt.Sprintf("%x", sum), "bytes": len(selected), "file_bytes": len(content), "line_count": len(lines), "line_ids": ids, "start_line": start, "end_line": last, "truncated": partial}
		if partial {
			m["next_action"] = "Increase max_bytes up to 67108864 or use the file download link for the complete file."
		}
		return mcpText(selected, m), nil
	}
	m := map[string]any{"ok": true, "action": "view", "path": path, "line_count": len(lines), "start_line": start, "end_line": last, "view": b.String(), "truncated": truncated}
	if truncated {
		m["next_action"] = "Increase max_bytes up to 67108864 or use the file download link for the complete file."
	}
	return mcpText(b.String(), m), nil
}

func TestNarrowViewAllocationBudget(t *testing.T) {
	p := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(p, []byte(strings.Repeat("abcdefg\n", 1000000)), 0600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{})
	defer s.Close()
	runtime.GC()
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	r, err := s.mcpFileEditor(map[string]any{"action": "view", "path": p, "start_line": 500000, "end_line": 500000, "raw": true})
	runtime.ReadMemStats(&b)
	if err != nil {
		t.Fatal(err)
	}
	if r["structuredContent"].(map[string]any)["text"] != "abcdefg\n" {
		t.Fatal("wrong selected line")
	}
	if n := b.TotalAlloc - a.TotalAlloc; n > 4<<20 {
		t.Fatalf("allocated %d bytes; narrow view budget %d", n, 4<<20)
	}
}
