package storagebudget

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBudgetIsMinimumOf500MiBAndFivePercent(t *testing.T) {
	if got := LimitForCapacity(20 << 30); got != 500<<20 {
		t.Fatalf("20GiB got=%d", got)
	}
	if got := LimitForCapacity(2 << 30); got != (2<<30)/20 {
		t.Fatalf("2GiB got=%d", got)
	}
}

// Every file counts once, for the innermost of nested roots; a root may be one
// file, and its siblings are not ours. Nothing is removed.
func TestMeasureCountsEveryFileOnce(t *testing.T) {
	base := t.TempDir()
	spool, logs := filepath.Join(base, "spool"), filepath.Join(base, "logs")
	outbox := filepath.Join(spool, "outbox")
	audit := filepath.Join(logs, "audit.jsonl")
	files := map[string]int{
		filepath.Join(spool, "a.stdout"):   8,
		filepath.Join(outbox, "job.json"):  4,
		audit:                              16,
		filepath.Join(logs, "another.log"): 32,
	}
	for path, size := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	missing := filepath.Join(base, "missing")
	bytes, err := Measure(t.Context(), []string{spool, outbox, audit, missing, ""})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{spool: 8, outbox: 4, audit: 16, missing: 0}
	if len(bytes) != len(want) {
		t.Fatalf("measured %v, want %v", bytes, want)
	}
	for root, size := range want {
		if bytes[root] != size {
			t.Errorf("%s: %d bytes, want %d", root, bytes[root], size)
		}
	}
	for path := range files {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}
