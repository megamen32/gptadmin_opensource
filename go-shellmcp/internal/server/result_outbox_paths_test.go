package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// One test per end-to-end path: the executor's receipt files, a Hub that
// answers with a fixed status, and the decisions in between. A schedule is
// made due by writing it, never by waiting for a timer.

// skipWithoutFilePermissions stops a test that makes a file or a directory
// unreadable: root reads whatever the permissions, and Windows has no read bit.
func skipWithoutFilePermissions(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("file permissions do not make a file unreadable here")
	}
}

// outboxTestServer answers every receipt POST with the status under test and
// counts only those posts; queue polls and heartbeats get an empty document.
func outboxTestServer(t *testing.T) (*httptest.Server, *atomic.Int64, *atomic.Int32) {
	t.Helper()
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	var results atomic.Int64
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/result") {
			results.Add(1)
			if status := int(status.Load()); status >= 300 {
				w.WriteHeader(status)
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":true,"id":%q,"owner_id":"a"}`, r.URL.Query().Get("job_id"))))
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(peer.Close)
	return peer, &results, &status
}

func outboxTestConfig(t *testing.T, peer *httptest.Server) Config {
	t.Helper()
	return Config{Name: "phone", HubURL: peer.URL, IdentityDir: t.TempDir(), OutboxDir: t.TempDir(), SpillDir: t.TempDir()}
}

// storeReceipt saves one receipt of this executor and returns its path.
func storeReceipt(t *testing.T, s *Server, cfg Config, id string) string {
	t.Helper()
	if err := s.storeOutbox(hub.TaskResult{ID: id, Result: map[string]any{"stdout": "kept"}}); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(cfg.OutboxDir, id+".json")
}

// dueAgain makes the entry's schedule due now, keeping its counters.
func dueAgain(t *testing.T, path string) {
	t.Helper()
	attempts, _, err := outboxSchedule(path)
	if err != nil {
		t.Fatal(err)
	}
	schedule, _ := json.Marshal(outboxRetry{Attempts: attempts, Refusals: outboxRefusals(path)})
	if err := os.WriteFile(retryPath(path), schedule, 0o600); err != nil {
		t.Fatal(err)
	}
}

// postRefused delivers the entry once against a Hub that refuses it.
func postRefused(t *testing.T, s *Server, id string) {
	t.Helper()
	if s.sendOutbox(context.Background(), id) {
		t.Fatal("a refused delivery was reported as sent")
	}
}

// A receipt the Hub finally refused is kept byte for byte, is not retried and
// no longer holds a drain.
func TestFinallyRefusedReceiptIsKeptAside(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			peer, results, answer := outboxTestServer(t)
			answer.Store(int32(status))
			cfg := outboxTestConfig(t, peer)
			s := New(cfg)
			defer s.Close()
			const id = "ot1.YQ.final"
			path := storeReceipt(t, s, cfg, id)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := s.OutboxPending(); got != 1 {
				t.Fatalf("an undelivered receipt does not hold the drain: %d", got)
			}
			// Right before the receipt is kept aside: its schedule leaves with it,
			// and only the record comes in its place.
			var storedBefore, scheduleSize int64
			for attempt := 1; attempt <= outboxRefusalLimit; attempt++ {
				if attempt > 1 {
					dueAgain(t, path)
				}
				if attempt == outboxRefusalLimit {
					storedBefore = s.storageStats().StorageBytes
					info, err := os.Stat(retryPath(path))
					if err != nil {
						t.Fatal(err)
					}
					scheduleSize = info.Size()
				}
				postRefused(t, s, id)
			}
			dead := outboxDeadDir(cfg.OutboxDir)
			if got := results.Load(); got != outboxRefusalLimit {
				t.Fatalf("receipt posted %d times, want %d", got, outboxRefusalLimit)
			}
			if kept, err := os.ReadFile(filepath.Join(dead, id+".json")); err != nil || !bytes.Equal(kept, before) {
				t.Fatalf("the kept-aside receipt differs from the one stored: %v", err)
			}
			raw, err := os.ReadFile(filepath.Join(dead, id+".undeliverable"))
			var record outboxKeptAsideReceipt
			if err != nil || json.Unmarshal(raw, &record) != nil {
				t.Fatalf("undeliverable record: %v", err)
			}
			if record.Status != status || record.Attempts != outboxRefusalLimit || record.Refusals != outboxRefusalLimit || record.KeptAsideAt == 0 {
				t.Fatalf("undeliverable record = %+v", record)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("the refused receipt is still in the outbox: %v", err)
			}
			if _, err := os.Stat(retryPath(path)); !os.IsNotExist(err) {
				t.Fatalf("the refused receipt kept its schedule: %v", err)
			}
			stats := s.storageStats()
			if stats.OutboxDrainPending != 0 || stats.OutboxDeadDepth != 1 {
				t.Fatalf("after the receipt was kept aside: %+v", stats)
			}
			recordInfo, err := os.Stat(filepath.Join(dead, id+".undeliverable"))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := stats.StorageBytes-storedBefore, recordInfo.Size()-scheduleSize; got != want {
				t.Fatalf("the stored bytes changed by %d when the receipt was kept aside; want %d", got, want)
			}
			// Nothing is retried once the Hub would accept it again.
			answer.Store(http.StatusOK)
			s.flushOutbox(context.Background())
			if got := results.Load(); got != outboxRefusalLimit {
				t.Fatalf("a kept-aside receipt was posted again: %d posts", got)
			}
		})
	}
}

// A refused credential or an unavailable Hub is not final: the receipt keeps
// its retry, and stops holding the drain after outboxGiveUpAttempts failed
// deliveries or once its file is outboxGiveUpAge old.
func TestOtherFailuresKeepTheReceiptAndReleaseTheDrain(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			peer, results, answer := outboxTestServer(t)
			answer.Store(int32(status))
			cfg := outboxTestConfig(t, peer)
			s := New(cfg)
			defer s.Close()
			const id = "ot1.YQ.retry"
			path := storeReceipt(t, s, cfg, id)
			for attempt := 1; attempt < outboxGiveUpAttempts; attempt++ {
				if attempt > 1 {
					dueAgain(t, path)
				}
				postRefused(t, s, id)
			}
			if got := s.OutboxPending(); got != 1 {
				t.Fatalf("after %d failed deliveries the receipt no longer holds the drain: %d", outboxGiveUpAttempts-1, got)
			}
			dueAgain(t, path)
			postRefused(t, s, id)
			if got := s.OutboxPending(); got != 0 {
				t.Fatalf("after %d failed deliveries the receipt still holds the drain: %d", outboxGiveUpAttempts, got)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("a receipt that can still deliver was removed: %v", err)
			}
			if attempts, _, _ := outboxSchedule(path); attempts != outboxGiveUpAttempts {
				t.Fatalf("schedule counts %d attempts, want %d", attempts, outboxGiveUpAttempts)
			}
			// With a backoff longer than any drain window the file's age releases the drain first.
			const old = "ot1.YQ.old"
			oldPath := storeReceipt(t, s, cfg, old)
			stamp := time.Now().Add(-outboxGiveUpAge)
			if err := os.Chtimes(oldPath, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			if got := s.OutboxPending(); got != 0 {
				t.Fatalf("a receipt %v old that was never tried still holds the drain", outboxGiveUpAge)
			}
			if got := s.storageStats().OutboxDepth; got != 2 {
				t.Fatalf("outbox depth = %d, want 2: the receipts are gone", got)
			}
			// Both deliver once the Hub accepts them again.
			answer.Store(http.StatusOK)
			dueAgain(t, path)
			s.flushOutbox(context.Background())
			if got := results.Load(); got != outboxGiveUpAttempts+2 {
				t.Fatalf("posts = %d, want %d", got, outboxGiveUpAttempts+2)
			}
			if entries, _ := os.ReadDir(cfg.OutboxDir); len(entries) != 0 {
				t.Fatalf("the outbox is not empty after both receipts were delivered: %v", entries)
			}
		})
	}
}

// A file in the outbox that is not this executor's receipt is evidence: it is
// left in place, never posted and never holds a drain, whatever its name,
// place or schedule.
func TestForeignOutboxFilesNeverHoldDrain(t *testing.T) {
	peer, results, answer := outboxTestServer(t)
	answer.Store(http.StatusOK)
	cfg := outboxTestConfig(t, peer)
	s := New(cfg)
	defer s.Close()
	scheduled, err := json.Marshal(outboxReceipt{NextAttemptAt: time.Now().Add(time.Hour).Unix(), JobID: "other",
		Payload: json.RawMessage(`{"id":"other","result":{}}`)})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"foreign-broken.json": []byte("{broken"),
		"..json":              []byte("{broken"),
		"sub/nested.json":     []byte("{broken"),
		"scheduled.json":      scheduled,
	}
	if err := os.MkdirAll(filepath.Join(cfg.OutboxDir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(cfg.OutboxDir, filepath.FromSlash(name)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.OutboxPending(); got != 0 {
		t.Fatalf("files that are not receipts hold the drain before the flush loop saw them: %d", got)
	}
	for pass := 0; pass < 3; pass++ {
		s.flushOutbox(context.Background())
	}
	if stats := s.storageStats(); stats.OutboxDepth != len(files) || stats.OutboxDrainPending != 0 {
		t.Fatalf("after three flushes: %+v", stats)
	}
	if got := results.Load(); got != 0 {
		t.Fatalf("files that are not receipts were posted %d times", got)
	}
	for name, data := range files {
		if raw, err := os.ReadFile(filepath.Join(cfg.OutboxDir, filepath.FromSlash(name))); err != nil || !bytes.Equal(raw, data) {
			t.Fatalf("%s changed: %q %v", name, raw, err)
		}
	}
	// A real receipt stored under a formerly foreign name counts again and delivers.
	storeReceipt(t, s, cfg, "scheduled")
	if got := s.OutboxPending(); got != 1 {
		t.Fatalf("a real receipt under a formerly foreign name does not count: %d", got)
	}
	s.flushOutbox(context.Background())
	if got := s.OutboxPending(); got != 0 {
		t.Fatalf("a delivered receipt still holds the drain: %d", got)
	}
	if got := results.Load(); got != 1 {
		t.Fatalf("receipts posted = %d, want 1", got)
	}
}

// A kept-aside receipt that is put back into the outbox is delivered once the
// Hub accepts it.
func TestReturnedReceiptResumesDelivery(t *testing.T) {
	peer, results, answer := outboxTestServer(t)
	answer.Store(http.StatusNotFound)
	cfg := outboxTestConfig(t, peer)
	s := New(cfg)
	defer s.Close()
	const id = "ot1.YQ.returned"
	path := storeReceipt(t, s, cfg, id)
	for attempt := 1; attempt <= outboxRefusalLimit; attempt++ {
		if attempt > 1 {
			dueAgain(t, path)
		}
		postRefused(t, s, id)
	}
	kept := filepath.Join(outboxDeadDir(cfg.OutboxDir), id+".json")
	answer.Store(http.StatusOK)
	if err := os.Rename(kept, path); err != nil {
		t.Fatal(err)
	}
	before := results.Load()
	s.flushOutbox(context.Background())
	if got := results.Load(); got != before+1 {
		t.Fatalf("the returned receipt was posted %d times, want 1", got-before)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the returned receipt was not delivered: %v", err)
	}
	if entries, _ := os.ReadDir(outboxDeadDir(cfg.OutboxDir)); len(entries) != 1 || entries[0].Name() != id+".undeliverable" {
		t.Fatalf("dead-letter directory after the return: %v", entries)
	}
}

// A copy returned while the first one stays kept aside and the Hub still
// refuses it is kept again under a name of its own: both copies and both
// records survive.
func TestReturnedCopyIsKeptUnderItsOwnName(t *testing.T) {
	peer, _, answer := outboxTestServer(t)
	answer.Store(http.StatusNotFound)
	cfg := outboxTestConfig(t, peer)
	s := New(cfg)
	defer s.Close()
	const id = "ot1.YQ.twice-refused"
	path := storeReceipt(t, s, cfg, id)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dead := outboxDeadDir(cfg.OutboxDir)
	first := filepath.Join(dead, id+".json")
	refuse := func() {
		t.Helper()
		for attempt := 1; attempt <= outboxRefusalLimit; attempt++ {
			if attempt > 1 {
				dueAgain(t, path)
			}
			postRefused(t, s, id)
		}
	}
	refuse()
	// The operator copied the file back instead of moving it.
	if data, err := os.ReadFile(first); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	refuse()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the returned copy is still in the outbox: %v", err)
	}
	if raw, err := os.ReadFile(first); err != nil || !bytes.Equal(raw, before) {
		t.Fatalf("the first kept-aside copy changed: %v", err)
	}
	entries, _ := os.ReadDir(dead)
	copies, records := 0, 0
	for _, entry := range entries {
		switch {
		case entry.Name() == id+".json":
			copies++
		case strings.HasPrefix(entry.Name(), id+".") && strings.HasSuffix(entry.Name(), ".json"):
			copies++
			if raw, err := os.ReadFile(filepath.Join(dead, entry.Name())); err != nil || !bytes.Equal(raw, before) {
				t.Fatalf("the second kept-aside copy differs from the receipt: %v", err)
			}
		case strings.HasSuffix(entry.Name(), ".undeliverable"):
			records++
		default:
			t.Fatalf("unexpected file in the dead-letter directory: %s", entry.Name())
		}
	}
	if copies != 2 || records != 2 {
		t.Fatalf("kept-aside copies = %d, records = %d; want 2 and 2: %v", copies, records, entries)
	}
	if stats := s.storageStats(); stats.OutboxDeadDepth != 2 || stats.OutboxDrainPending != 0 {
		t.Fatalf("after the copy was kept aside: %+v", stats)
	}
}

// A receipt stored again under a known ID starts with a clean schedule: it
// inherits neither the delay nor the final refusals of its earlier life.
func TestRestoredReceiptStartsWithCleanSchedule(t *testing.T) {
	peer, _, answer := outboxTestServer(t)
	answer.Store(http.StatusNotFound)
	cfg := outboxTestConfig(t, peer)
	s := New(cfg)
	defer s.Close()
	const id = "ot1.YQ.again"
	path := storeReceipt(t, s, cfg, id)
	stale, _ := json.Marshal(outboxRetry{Attempts: 9, NextAttemptAt: time.Now().Add(time.Hour).Unix(), Refusals: outboxRefusalLimit - 1})
	if err := os.WriteFile(retryPath(path), stale, 0o600); err != nil {
		t.Fatal(err)
	}
	storeReceipt(t, s, cfg, id)
	if _, err := os.Stat(retryPath(path)); !os.IsNotExist(err) {
		t.Fatal("a restored receipt inherited the schedule of its earlier life")
	}
	postRefused(t, s, id)
	if got := outboxRefusals(path); got != 1 {
		t.Fatalf("a restored receipt inherited %d final refusals, want 1", got)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("a restored receipt was kept aside after one final answer: %v", err)
	}
}

// A kept-aside receipt still proves that this executor already ran the job: a
// start of the same ID is refused even when the dispatch journal has no claim
// for it any more.
func TestKeptAsideReceiptRefusesSecondStart(t *testing.T) {
	peer, _, answer := outboxTestServer(t)
	answer.Store(http.StatusNotFound)
	cfg := outboxTestConfig(t, peer)
	s := New(cfg)
	defer s.Close()
	id := fmt.Sprintf("ot1.YQ.t1_%d_%s", time.Now().Unix()-3600, "0123456789abcdef0123456789abcdef")
	path := storeReceipt(t, s, cfg, id)
	for attempt := 1; attempt <= outboxRefusalLimit; attempt++ {
		if attempt > 1 {
			dueAgain(t, path)
		}
		postRefused(t, s, id)
	}
	if _, err := os.Stat(filepath.Join(outboxDeadDir(cfg.OutboxDir), id+".json")); err != nil {
		t.Fatalf("receipt was not kept aside: %v", err)
	}
	if seen, err := s.updateDispatch(id, time.Now(), false); err != nil || !seen {
		t.Fatalf("a kept-aside receipt does not refuse a start: seen=%v err=%v", seen, err)
	}
	other := fmt.Sprintf("ot1.YQ.t1_%d_%s", time.Now().Unix()-3600, "fedcba9876543210fedcba9876543210")
	if seen, err := s.updateDispatch(other, time.Now(), false); err != nil || seen {
		t.Fatalf("a job without a receipt was refused: seen=%v err=%v", seen, err)
	}
}

// A kept-aside receipt that was moved back and is refused again is kept aside
// under its own name again, where it still refuses a second start of the job.
func TestReturnedReceiptRefusedAgainIsKeptUnderItsOwnName(t *testing.T) {
	peer, _, answer := outboxTestServer(t)
	answer.Store(http.StatusNotFound)
	cfg := outboxTestConfig(t, peer)
	s := New(cfg)
	defer s.Close()
	id := fmt.Sprintf("ot1.YQ.t1_%d_%s", time.Now().Unix()-3600, "0123456789abcdef0123456789abcdef")
	path := storeReceipt(t, s, cfg, id)
	refuse := func() {
		t.Helper()
		for attempt := 1; attempt <= outboxRefusalLimit; attempt++ {
			if attempt > 1 {
				dueAgain(t, path)
			}
			postRefused(t, s, id)
		}
	}
	kept := filepath.Join(outboxDeadDir(cfg.OutboxDir), id+".json")
	refuse()
	// The operator moved the file back and left its record behind.
	if err := os.Rename(kept, path); err != nil {
		t.Fatal(err)
	}
	refuse()
	if entries, err := os.ReadDir(outboxDeadDir(cfg.OutboxDir)); err != nil || len(entries) != 2 {
		t.Fatalf("kept aside again: %v, %v; want the receipt and its record only", entries, err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("the receipt refused again was not kept under its own name: %v", err)
	}
	if seen, err := s.updateDispatch(id, time.Now(), false); err != nil || !seen {
		t.Fatalf("a receipt kept aside again does not refuse a start: seen=%v err=%v", seen, err)
	}
}

// While the dead-letter directory cannot be read, nothing is moved into it:
// the refused receipt stays in the outbox and an earlier copy is not replaced.
func TestKeptAsideWaitsWhileDeadLetterCannotBeRead(t *testing.T) {
	skipWithoutFilePermissions(t)
	peer, _, answer := outboxTestServer(t)
	answer.Store(http.StatusNotFound)
	cfg := outboxTestConfig(t, peer)
	s := New(cfg)
	defer s.Close()
	const id = "ot1.YQ.cannot-read"
	path := storeReceipt(t, s, cfg, id)
	dead := outboxDeadDir(cfg.OutboxDir)
	original := []byte("the copy kept aside earlier")
	if err := os.MkdirAll(dead, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dead, id+".json"), original, 0o600); err != nil {
		t.Fatal(err)
	}
	// The directory can still be written into: only the look at what is already
	// there keeps a move from replacing it.
	if err := os.Chmod(dead, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dead, 0o700) })
	for attempt := 1; attempt <= outboxRefusalLimit; attempt++ {
		if attempt > 1 {
			dueAgain(t, path)
		}
		postRefused(t, s, id)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the receipt left the outbox while the dead-letter directory could not be read: %v", err)
	}
	if err := os.Chmod(dead, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dead)
	if err != nil || len(entries) != 1 {
		t.Fatalf("dead-letter directory after the refused receipt: %v, %v", entries, err)
	}
	if kept, err := os.ReadFile(filepath.Join(dead, id+".json")); err != nil || !bytes.Equal(kept, original) {
		t.Fatalf("the copy kept aside earlier changed: %q %v", kept, err)
	}
}

// A receipt that could not be read at one look is neither delivered nor taken
// for a foreign file: a drain keeps waiting for it, nothing is remembered, and
// it delivers once it can be read, with the file just as it was.
func TestUnreadableReceiptIsLookedAtAgain(t *testing.T) {
	skipWithoutFilePermissions(t)
	peer, results, answer := outboxTestServer(t)
	answer.Store(http.StatusOK)
	cfg := outboxTestConfig(t, peer)
	s := New(cfg)
	defer s.Close()
	const id = "ot1.YQ.unreadable"
	path := storeReceipt(t, s, cfg, id)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("the receipt stayed readable")
	}
	for look := 0; look < 3; look++ {
		s.flushOutbox(context.Background())
		if got := s.OutboxPending(); got != 1 {
			t.Fatalf("a receipt that could not be read does not hold the drain: %d", got)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("restoring the permissions changed the file: %d %v, want %d %v", after.Size(), after.ModTime(), before.Size(), before.ModTime())
	}
	s.flushOutbox(context.Background())
	if got := results.Load(); got != 1 {
		t.Fatalf("the receipt was delivered %d times after one failed read, want 1", got)
	}
	if got := s.OutboxPending(); got != 0 {
		t.Fatalf("a delivered receipt still holds the drain: %d", got)
	}
}

// A receipt whose ID leaves no room for a name beside the outbox is not kept
// aside: it stays in the outbox with its schedule and no longer holds a drain.
func TestReceiptWithALongIDIsNotKeptAside(t *testing.T) {
	peer, _, answer := outboxTestServer(t)
	answer.Store(http.StatusNotFound)
	cfg := outboxTestConfig(t, peer)
	s := New(cfg)
	defer s.Close()
	id := strings.Repeat("a", outboxKeepAsideMaxID+1)
	path := storeReceipt(t, s, cfg, id)
	for attempt := 1; attempt <= outboxRefusalLimit; attempt++ {
		if attempt > 1 {
			dueAgain(t, path)
		}
		postRefused(t, s, id)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("a receipt that cannot be named beside the outbox left it: %v", err)
	}
	if _, err := os.Stat(retryPath(path)); err != nil {
		t.Fatalf("the receipt lost its schedule: %v", err)
	}
	if got := outboxRefusals(path); got != outboxRefusalLimit {
		t.Fatalf("final refusals = %d, want %d", got, outboxRefusalLimit)
	}
	if _, err := os.Stat(outboxDeadDir(cfg.OutboxDir)); !os.IsNotExist(err) {
		t.Fatalf("a dead-letter directory was created for it: %v", err)
	}
	if got := s.OutboxPending(); got != 0 {
		t.Fatalf("a receipt finally refused %d times still holds the drain: %d", outboxRefusalLimit, got)
	}
}

// With a trailing slash on the outbox's path the dead-letter directory is
// still beside the outbox: a kept-aside receipt is counted once.
func TestDeadLetterStaysBesideAnOutboxPathWithATrailingSlash(t *testing.T) {
	peer, _, answer := outboxTestServer(t)
	answer.Store(http.StatusNotFound)
	cfg := outboxTestConfig(t, peer)
	cfg.OutboxDir += "/"
	s := New(cfg)
	defer s.Close()
	const id = "ot1.YQ.slash"
	path := storeReceipt(t, s, cfg, id)
	for attempt := 1; attempt <= outboxRefusalLimit; attempt++ {
		if attempt > 1 {
			dueAgain(t, path)
		}
		postRefused(t, s, id)
	}
	if _, err := os.Stat(filepath.Join(outboxDeadDir(cfg.OutboxDir), id+".json")); err != nil {
		t.Fatalf("the refused receipt was not kept aside beside the outbox: %v", err)
	}
	if stats := s.storageStats(); stats.OutboxDepth != 0 || stats.OutboxDeadDepth != 1 || stats.OutboxDrainPending != 0 {
		t.Fatalf("a kept-aside receipt is counted in the outbox as well: %+v", stats)
	}
}

// With a relative outbox path the flush loop and a drain name an entry the same
// way: the one look at the file is remembered by both, not once per drain.
func TestRelativeOutboxPathSharesOneLookAtARceipt(t *testing.T) {
	peer, _, answer := outboxTestServer(t)
	answer.Store(http.StatusServiceUnavailable)
	cfg := outboxTestConfig(t, peer)
	t.Chdir(t.TempDir())
	cfg.SpillDir, cfg.OutboxDir = "spool", filepath.Join("spool", "outbox")
	if err := os.MkdirAll(cfg.OutboxDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s := New(cfg)
	defer s.Close()
	const id = "ot1.YQ.relative"
	path := storeReceipt(t, s, cfg, id)
	for pass := 0; pass < 3; pass++ {
		s.flushOutbox(context.Background())
		if got := s.OutboxPending(); got != 1 {
			t.Fatalf("pass %d: a receipt waiting for its retry does not hold the drain: %d", pass, got)
		}
	}
	s.outboxCheckedMu.Lock()
	defer s.outboxCheckedMu.Unlock()
	if len(s.outboxChecked) != 1 {
		t.Fatalf("one receipt is remembered under %d names: %v", len(s.outboxChecked), s.outboxChecked)
	}
	if _, known := s.outboxChecked[path]; !known {
		t.Fatalf("the receipt is not remembered under its name %q: %v", path, s.outboxChecked)
	}
}
