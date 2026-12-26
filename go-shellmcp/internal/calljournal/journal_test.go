package calljournal

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func code(n int) *int { return &n }

func args(t testing.TB, v any) json.RawMessage {
	t.Helper()
	return EncodeArgs(v)
}

func flush(t testing.TB, j *Journal) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	j.Flush(ctx)
	if ctx.Err() != nil {
		t.Fatal("flush did not finish")
	}
}

func record(t testing.TB, j *Journal, n int, scope, cmd string, exit int) {
	id := fmt.Sprintf("job-%06d", n)
	j.Start(Call{ID: id, At: int64(1000 + n), Scope: scope, Tool: "shell_exec", Caller: Caller{Session: "chat-" + scope}, Args: args(t, map[string]any{"cmd": cmd})})
	j.End(Outcome{ID: id, At: int64(1000 + n), Code: code(exit), MS: 5, Out: 10})
}

func read(t testing.TB, dir string, q Query) Page {
	t.Helper()
	page, err := Read(context.Background(), dir, q)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestTheCommandAndItsEndAreReadBack(t *testing.T) {
	dir := t.TempDir()
	j := Open(dir, 10<<20)
	defer j.Close()
	record(t, j, 1, "a", "systemctl restart nginx", 0)
	record(t, j, 2, "b", "rm -rf /tmp/x && echo <ok>", 3)
	j.Start(Call{ID: "still", At: 1003, Scope: "a", Tool: "shell_exec", Args: args(t, map[string]any{"cmd": "sleep 60"})})
	flush(t, j)

	page := read(t, dir, Query{Scope: "*", Limit: 10})
	if len(page.Calls) != 3 || page.Next != "" {
		t.Fatalf("page: %+v", page)
	}
	if page.Calls[0].ID != "still" || page.Calls[0].End != nil {
		t.Fatalf("a running call must come first and have no end: %+v", page.Calls[0])
	}
	if got := page.Calls[1]; got.End == nil || *got.End.Code != 3 || !bytes.Contains(got.Args, []byte("rm -rf")) {
		t.Fatalf("second: %+v", got)
	}
	if own := read(t, dir, Query{Scope: "a", Limit: 10}); len(own.Calls) != 2 {
		t.Fatalf("one owner must see only own calls: %+v", own.Calls)
	}
	if bad := read(t, dir, Query{Scope: "*", Limit: 10, Failed: true}); len(bad.Calls) != 1 || bad.Calls[0].ID != "job-000002" {
		t.Fatalf("failed only: %+v", bad.Calls)
	}
	if found := read(t, dir, Query{Scope: "*", Limit: 10, Text: `ECHO <ok>`}); len(found.Calls) != 1 {
		t.Fatalf("text search: %+v", found.Calls)
	}
	// The owner reads the files without BezHands. The macOS gzip prints nothing
	// from a block that is still open, so end it first.
	j.Close()
	files, _ := filepath.Glob(filepath.Join(dir, "*.gz"))
	out, _ := exec.Command("sh", "-c", "gzip -dc "+files[0]+" 2>/dev/null").Output()
	if !strings.Contains(string(out), "systemctl restart nginx") {
		t.Fatalf("gzip gave %q", out)
	}
}

func TestPagesCoverEverythingOnceAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	j := Open(dir, minSegmentBytes*8*1000)
	rnd := rand.New(rand.NewSource(1))
	const n = 9000
	for i := range n {
		// Ends arrive out of order, some a long time after the request.
		id := fmt.Sprintf("job-%06d", i)
		j.Start(Call{ID: id, At: int64(i + 1), Scope: "a", Tool: "t", Args: args(t, map[string]any{"cmd": fmt.Sprint(rnd.Int63(), rnd.Int63(), rnd.Int63())})})
		if i >= 7 {
			j.End(Outcome{ID: fmt.Sprintf("job-%06d", i-7), At: int64(i), Code: code((i - 7) % 2)})
		}
		if i%1500 == 1499 {
			flush(t, j)
		}
	}
	j.Close()
	j = Open(dir, minSegmentBytes*8*1000) // a restart starts another file
	record(t, j, n, "a", "last", 0)
	j.Close()
	if files, _ := listSegments(dir); len(files) < 2 {
		t.Fatalf("expected several files, got %d", len(files))
	}
	want, q := n, Query{Scope: "a", Limit: 150}
	for {
		page := read(t, dir, q)
		for _, c := range page.Calls {
			if c.ID != fmt.Sprintf("job-%06d", want) {
				t.Fatalf("got %s, want job-%06d", c.ID, want)
			}
			ended := want < n-7 || want == n
			if (c.End != nil) != ended || ended && want != n && *c.End.Code != want%2 {
				t.Fatalf("%s: end %+v", c.ID, c.End)
			}
			want--
		}
		if q.Cursor = page.Next; q.Cursor == "" {
			break
		}
	}
	if want != -1 {
		t.Fatalf("stopped at %d", want)
	}
}

func TestOldFilesGoWhenTheLimitIsReached(t *testing.T) {
	dir := t.TempDir()
	const limit = 1 << 20
	j := Open(dir, limit)
	rnd := rand.New(rand.NewSource(2))
	for i := range 3000 {
		noise := make([]byte, 700)
		rnd.Read(noise)
		record(t, j, i, "a", fmt.Sprintf("%x", noise), 0)
		if i%200 == 0 {
			flush(t, j)
			if size := Size(dir); size > limit {
				t.Fatalf("%d bytes on disk, limit %d", size, limit)
			}
		}
	}
	j.Close()
	size := Size(dir)
	if size > limit || size < limit/2 {
		t.Fatalf("%d bytes on disk, limit %d", size, limit)
	}
	if page := read(t, dir, Query{Scope: "a", Limit: 1}); page.Calls[0].ID != "job-002999" {
		t.Fatalf("newest is %s", page.Calls[0].ID)
	}
	j = Open(dir, 200<<10)
	record(t, j, 4000, "a", "x", 0)
	flush(t, j)
	j.Close()
	if size := Size(dir); size > 200<<10 {
		t.Fatalf("a smaller limit left %d bytes", size)
	}
}

func TestPowerCutLeavesTheRestReadable(t *testing.T) {
	dir := t.TempDir()
	j := Open(dir, 10<<20)
	for i := range 2000 {
		record(t, j, i, "a", strings.Repeat(fmt.Sprint(i, " "), 60), 0)
	}
	flush(t, j)
	record(t, j, 2000, "a", "tail", 0)
	flush(t, j)
	files, _ := listSegments(dir)
	path := filepath.Join(dir, files[len(files)-1].name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Not closed: this is what a machine that lost power leaves behind.
	for _, damaged := range [][]byte{raw[:len(raw)-9], append(bytes.Clone(raw[:len(raw)-9]), make([]byte, 4096)...)} {
		other := t.TempDir()
		if err := os.WriteFile(filepath.Join(other, files[len(files)-1].name), damaged, 0o600); err != nil {
			t.Fatal(err)
		}
		next := Open(other, 10<<20)
		record(t, next, 3000, "a", "after the restart", 0)
		flush(t, next)
		seen, q := 0, Query{Scope: "a", Limit: MaxPage}
		for {
			page := read(t, other, q)
			seen += len(page.Calls)
			if q.Cursor = page.Next; q.Cursor == "" {
				break
			}
		}
		next.Close()
		if seen < 1990 {
			t.Fatalf("only %d of 2002 calls survived", seen)
		}
	}
	j.Close()
}

// A pipe nobody reads behaves like a disk that stopped: write never returns.
func TestStoppedDiskNeverHoldsTheCaller(t *testing.T) {
	dir := t.TempDir()
	j := &Journal{dir: dir, wake: make(chan struct{}, 1), flushes: make(chan chan struct{}, 4), stop: make(chan struct{}), done: make(chan struct{})}
	j.limit.Store(10 << 20)
	j.enabled.Store(true)
	unread, disk, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer unread.Close()
	blocked := make(chan struct{})
	go func() {
		defer close(j.done)
		w := segmentWriter{journal: j, file: disk, full: 1 << 40}
		<-j.wake
		close(blocked)
		for {
			batch, _ := j.take()
			for _, line := range batch {
				if w.append(line) != nil {
					return
				}
			}
		}
	}()
	var slowest time.Duration
	rnd := rand.New(rand.NewSource(3))
	for i := range 20000 {
		noise := make([]byte, 100)
		rnd.Read(noise)
		began := time.Now()
		record(t, j, i, "a", fmt.Sprintf("%x", noise), 0)
		slowest = max(slowest, time.Since(began))
	}
	<-blocked
	j.mu.Lock()
	lost, queued := j.lost, j.queued
	j.mu.Unlock()
	if lost == 0 || queued > queueBytes {
		t.Fatalf("lost %d, queued %d bytes", lost, queued)
	}
	if slowest > 500*time.Millisecond {
		t.Fatalf("a call waited %s", slowest)
	}
	began := time.Now()
	j.Close()
	if waited := time.Since(began); waited > closeWait+time.Second {
		t.Fatalf("close waited %s", waited)
	}
	disk.Close()
}

func TestAFullDiskLosesRecordsAndSaysSo(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "calls")
	if err := os.WriteFile(dir, nil, 0o600); err != nil { // the folder cannot be made
		t.Fatal(err)
	}
	j := Open(dir, 10<<20)
	defer j.Close()
	record(t, j, 1, "a", "x", 0)
	flush(t, j)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	time.Sleep(retryAfter + 200*time.Millisecond)
	record(t, j, 2, "a", "y", 0)
	flush(t, j)
	page := read(t, dir, Query{Scope: "a", Limit: 5})
	if len(page.Calls) != 1 || page.Lost != 2 {
		t.Fatalf("page %+v", page)
	}
}

func TestOffRecordsNothing(t *testing.T) {
	dir := t.TempDir()
	j := Open(dir, 0)
	j.SetEnabled(false)
	record(t, j, 1, "a", "x", 0)
	j.Close()
	if page := read(t, dir, Query{Scope: "*", Limit: 5}); len(page.Calls) != 0 {
		t.Fatalf("page %+v", page)
	}
	var none *Journal
	none.Start(Call{})
	none.Flush(context.Background())
	none.Close()
}

func TestTrim(t *testing.T) {
	short := map[string]any{"cmd": "ls -la", "argv": []any{"a", "b"}, "n": 3.0}
	if got, cut := Trim(short, 1000); cut != 0 || fmt.Sprint(got) != fmt.Sprint(short) {
		t.Fatalf("%v %d", got, cut)
	}
	long := strings.Repeat("слово ", 1000)
	got, cut := Trim(map[string]any{"cmd": long, "data_base64": strings.Repeat("QUJD", 50000)}, 500)
	raw := string(args(t, got))
	if len(raw) > 1000 || cut < 200000 || !strings.Contains(raw, "bytes not kept") || !strings.Contains(raw, "слово") {
		t.Fatalf("cut %d: %s", cut, raw)
	}
}

func TestSizePerCallAndIdleMemory(t *testing.T) {
	dir := t.TempDir()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	j := Open(dir, 100<<20)
	const n = 300
	for i := range n {
		record(t, j, i, strings.Repeat("ab", 8), fmt.Sprintf("cd /srv/app%d && git status --short | head -%d && systemctl --no-pager status worker-%d", i%7, i, i%13), i%5)
		flush(t, j) // the worst case: every call is written alone
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	per := Size(dir) / n
	t.Logf("%d bytes a call on disk, %d KiB of memory while writing", per, (int64(after.HeapAlloc)-int64(before.HeapAlloc))>>10)
	if per > 400 {
		t.Fatalf("%d bytes a call", per)
	}
	if grew := int64(after.HeapAlloc) - int64(before.HeapAlloc); grew > 2<<20 {
		t.Fatalf("%d bytes of memory", grew)
	}
	j.Close()
}

func TestBrokenFilesAreSkipped(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"calls-20260101T000000.000Z-1-0001.jsonl.gz": "not gzip at all",
		"calls-nonsense.jsonl.gz":                    "x",
		"notes.txt":                                  "x",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	_, _ = io.WriteString(gz, "{broken\n{\"id\":\"one\",\"t\":5,\"scope\":\"a\",\"tool\":\"t\"}\n")
	_ = gz.Close()
	if err := os.WriteFile(filepath.Join(dir, "calls-20260102T000000.000Z-1-0001.jsonl.gz"), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if page := read(t, dir, Query{Scope: "a", Limit: 5}); len(page.Calls) != 1 || page.Calls[0].ID != "one" {
		t.Fatalf("page %+v", page)
	}
	for _, q := range []Query{{Scope: "a"}, {Limit: 5}, {Scope: "a", Limit: 5, Cursor: "zzz"}, {Scope: "a", Limit: 5, Cursor: cursor{File: "../x"}.encode()}} {
		if _, err := Read(context.Background(), dir, q); err == nil {
			t.Fatalf("accepted %+v", q)
		}
	}
}

// A call can start before the file that holds it is opened.
func TestUntilFindsCallsOlderThanTheirFile(t *testing.T) {
	j := Open(t.TempDir(), 1<<20)
	defer j.Close()
	at := time.Now().Add(-2 * time.Minute).UnixMilli()
	j.Start(Call{ID: "waited", At: at, Scope: "a", Tool: "shell_exec", Args: args(t, map[string]any{"cmd": "true"})})
	flush(t, j)
	page, err := Read(context.Background(), j.Dir(), Query{Scope: "a", Until: at, Limit: 5})
	if err != nil || len(page.Calls) != 1 {
		t.Fatalf("calls %v, %v", page.Calls, err)
	}
}
