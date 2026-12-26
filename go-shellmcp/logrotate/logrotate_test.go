package logrotate

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func swapUnder(mu *sync.Mutex) func(func() error) error {
	return func(replace func() error) error { mu.Lock(); defer mu.Unlock(); return replace() }
}

// lines reads the whole journal back: compressed parts, then the open file.
func lines(t *testing.T, path string) (out []string) {
	t.Helper()
	_, packed := Files(path)
	for _, name := range append(packed, path) {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(f)
		if strings.HasSuffix(name, ".gz") {
			z, err := gzip.NewReader(f)
			if err != nil {
				t.Fatal(err)
			}
			scanner = bufio.NewScanner(z)
		}
		for scanner.Scan() {
			out = append(out, scanner.Text())
		}
		if err := scanner.Err(); err != nil {
			t.Fatal(name, err)
		}
		f.Close()
	}
	return out
}

func TestNoLineIsLostOrRepeatedWhileOthersAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	var mu sync.Mutex
	const count = 20000
	written := make(chan struct{})
	go func() {
		defer close(written)
		for i := range count {
			mu.Lock()
			f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err == nil {
				fmt.Fprintf(f, "%08d %s\n", i, strings.Repeat("x", 80))
				f.Close()
			}
			mu.Unlock()
		}
	}()
	rotations, now := 0, time.Now().Add(-time.Hour)
	for open := true; open; {
		select {
		case <-written:
			open = false
		default:
		}
		now = now.Add(time.Millisecond)
		done, err := Rotate(path, now, Options{Segment: 200 << 10, Tail: 50 << 10, Swap: swapUnder(&mu)})
		if err != nil {
			t.Fatal(err)
		}
		if done {
			rotations++
		}
	}
	if rotations < 3 {
		t.Fatalf("%d rotations", rotations)
	}
	if err := Compact(context.Background(), path, time.Now(), 1<<30, 0); err != nil {
		t.Fatal(err)
	}
	if aside, _ := Files(path); len(aside) != 0 {
		t.Fatalf("left uncompressed: %v", aside)
	}
	got := lines(t, path)
	if len(got) != count {
		t.Fatalf("%d lines of %d", len(got), count)
	}
	for i, line := range got {
		if !strings.HasPrefix(line, fmt.Sprintf("%08d ", i)) {
			t.Fatalf("line %d: %.20s", i, line)
		}
	}
}

func TestALargeOldJournalFitsTheLimitAndKeepsTheNewest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	const count = 700000
	for i := range count {
		fmt.Fprintf(w, "{\"n\":%d,\"v\":\"%x\"}\n", i, uint64(i)*0x9e3779b97f4a7c15)
	}
	w.Flush()
	f.Close()
	var mu sync.Mutex
	if done, err := Rotate(path, time.Now().Add(-time.Hour), Options{Segment: 1 << 20, Header: []byte("{\"head\":1}\n"), Swap: swapUnder(&mu)}); err != nil || !done {
		t.Fatal(done, err)
	}
	if data, _ := os.ReadFile(path); string(data) != "{\"head\":1}\n" {
		t.Fatalf("new file: %.100s", data)
	}
	const keep = 6 << 20
	// A stopped run leaves the original, and the next one finishes.
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Compact(stopped, path, time.Now(), keep, 1<<20); err == nil {
		t.Fatal("a cancelled run went on")
	}
	if aside, _ := Files(path); len(aside) != 1 {
		t.Fatalf("original lost: %v", aside)
	}
	if err := Compact(context.Background(), path, time.Now(), keep, 0); err != nil {
		t.Fatal(err)
	}
	if size := Bytes(path); size > keep || size == 0 {
		t.Fatalf("kept %d of %d", size, keep)
	}
	got := lines(t, path)
	if last := got[len(got)-2]; !strings.HasPrefix(last, fmt.Sprintf("{\"n\":%d,", count-1)) {
		t.Fatalf("newest line lost: %s", last)
	}
	left, _ := filepath.Glob(path + ".*.tmp")
	if len(left) > 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestAFreshOrSmallJournalIsLeftAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	never := Options{Segment: 100, Swap: func(func() error) error { t.Fatal("swapped"); return nil }}
	if done, err := Rotate(path, time.Now(), never); done || err != nil {
		t.Fatal("missing file", done, err)
	}
	os.WriteFile(path, []byte("one\n"), 0o600)
	if done, err := Rotate(path, time.Now(), never); done || err != nil {
		t.Fatal("small file", done, err)
	}
	// Set aside a moment ago: a writer may still hold it.
	var mu sync.Mutex
	if done, err := Rotate(path, time.Now(), Options{Segment: 1, Swap: swapUnder(&mu)}); !done || err != nil {
		t.Fatal(done, err)
	}
	if err := Compact(context.Background(), path, time.Now(), 0, 0); err != nil {
		t.Fatal(err)
	}
	if aside, _ := Files(path); len(aside) != 1 {
		t.Fatalf("aside: %v", aside)
	}
}
