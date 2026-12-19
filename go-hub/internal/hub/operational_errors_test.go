package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestOperationalFailureClassificationAndRetentionLimits(t *testing.T) {
	id := "71000000000000000000000000000000"
	at := time.Date(2026, 12, 19, 1, 0, 0, 0, time.FixedZone("operator", 3600))
	tests := []struct {
		status int
		known  operationalFailure
		wanted string
	}{
		{200, operationalFailure{}, ""},
		{401, operationalFailure{}, ""},
		{429, operationalFailure{}, ""},
		{504, operationalFailure{}, "http_server_error"},
		{409, operationalFailure{"writer_bearer_admission", "control_source_mismatch"}, "control_source_mismatch"},
		{429, operationalFailure{"writer_bearer_admission", "admission_capacity"}, "admission_capacity"},
		{504, operationalFailure{"writer_bearer_admission", "SECRET_input"}, "unspecified"},
	}
	for _, tc := range tests {
		record, ok := operationalRecord(at, id, tc.status, tc.known)
		if ok != (tc.wanted != "") || ok && (record.Reason != tc.wanted || record.Time.Location() != time.UTC || record.RequestID != id) {
			t.Errorf("status %d: unexpected classification = %#v %t", tc.status, record, ok)
		}
	}
	for _, raw := range []string{"0", "-1", "104857600000", "invalid"} {
		if bytes, ok := operationalSegmentBytes(raw); ok || bytes != operationalDefaultSegment {
			t.Errorf("invalid limit %q did not choose known default: %d %v", raw, bytes, ok)
		}
	}
	if n, ok := operationalSegmentBytes("65536"); !ok || n != 65536 {
		t.Fatal("documented minimum configuration not accepted")
	}
}

func TestOperationalErrorConcurrentWritersAndIndependentRotation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "operational-errors")
	at := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	const count = 12
	const firstID = "00000000000000000000000000000001"
	record, _ := operationalRecord(at, firstID, 504, operationalFailure{"writer_bearer_admission", "timeout"})
	line, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	maxSegment := int64((len(line) + 1) * count / 2)
	a := &operationalErrorStore{dir: dir, segmentBytes: maxSegment, now: now}
	b := &operationalErrorStore{dir: dir, segmentBytes: maxSegment, now: now}
	var wg sync.WaitGroup
	for i := 1; i <= count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			store := a
			if i%2 == 0 {
				store = b
			}
			store.record(fmt.Sprintf("%032x", i), 504, operationalFailure{"writer_bearer_admission", "timeout"})
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, name := range []string{operationalPreviousFile, operationalErrorFile} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(raw)) > maxSegment {
			t.Fatalf("segment exceeded independent budget: %s %d", name, len(raw))
		}
		for _, line := range bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'}) {
			var got operationalErrorRecord
			if err := json.Unmarshal(line, &got); err != nil || seen[got.RequestID] || got.Status != 504 {
				t.Fatalf("duplicated, torn, or incorrect record: %q, err=%v", line, err)
			}
			seen[got.RequestID] = true
		}
	}
	if len(seen) != count || a.failedWrites.Load()+b.failedWrites.Load() != 0 {
		t.Fatalf("unexpected loss across two writers: %d of %d", len(seen), count)
	}
}

func TestOperationalErrorStoreRefusesAliasAndCountsFailure(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "private")
	target := filepath.Join(base, "outside")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(path, operationalErrorFile)); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	store := &operationalErrorStore{dir: path, segmentBytes: operationalDefaultSegment, now: time.Now}
	store.record("71000000000000000000000000000000", 503, operationalFailure{})
	if raw, err := os.ReadFile(target); err != nil || string(raw) != "unchanged" || store.failedWrites.Load() != 1 {
		t.Fatal("storage failure was hidden or addressed outside the private store")
	}
}
