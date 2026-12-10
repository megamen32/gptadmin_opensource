package server

import (
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// Every decision about executor receipts as a table: data in, answer out.
// Nothing here touches a file, a clock or the network.

func TestOutboxDeadDir(t *testing.T) {
	cases := []struct {
		name      string
		outboxDir string
	}{
		{"a plain path", "/var/lib/node/spool/outbox"},
		{"a trailing slash", "/var/lib/node/spool/outbox/"},
		{"doubled separators", "/var/lib//node//spool//outbox"},
		{"a relative path", "spool/outbox"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outbox := filepath.Clean(tc.outboxDir)
			want := filepath.Join(filepath.Dir(outbox), filepath.Base(outbox)+".dead")
			if got := outboxDeadDir(tc.outboxDir); got != want {
				t.Fatalf("outboxDeadDir(%q) = %q; want %q", tc.outboxDir, got, want)
			}
		})
	}
}

func TestOutboxKeepAsideFits(t *testing.T) {
	// The bound is the longest name the outbox's filesystem accepts.
	longest := strings.Repeat("a", outboxKeepAsideMaxID) + ".1234567890.000000.undeliverable"
	if len(longest) != outboxNameMax {
		t.Fatalf("the longest name of a receipt that still fits is %d bytes, want %d", len(longest), outboxNameMax)
	}
	cases := []struct {
		name string
		id   string
		want bool
	}{
		{"a receipt of the fleet", "ot1.MGFlZjVlMTE3NGU3ZmQ3NTRiYmJjNGJhZmJlMjZjNTc.t1_1796815123_94f407be344695648bf67e1b98732629", true},
		{"the longest ID that still fits", strings.Repeat("a", outboxKeepAsideMaxID), true},
		{"one byte longer", strings.Repeat("a", outboxKeepAsideMaxID+1), false},
		{"the longest ID the outbox takes", strings.Repeat("a", 245), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := outboxKeepAsideFits(tc.id); got != tc.want {
				t.Fatalf("outboxKeepAsideFits(ID of %d bytes) = %v; want %v", len(tc.id), got, tc.want)
			}
		})
	}
}

func TestInsideStorageRoots(t *testing.T) {
	spool := filepath.Join("var", "lib", "node", "spool")
	dead := filepath.Join(spool, "outbox.dead")
	cases := []struct {
		name  string
		dir   string
		roots []string
		want  bool
	}{
		{"inside the spool root", dead, []string{spool, filepath.Join(spool, "outbox")}, true},
		{"inside a later root", dead, []string{filepath.Join("var", "log", "audit.json"), spool}, true},
		{"beside every root", dead, []string{filepath.Join(spool, "outbox")}, false},
		{"no roots at all", dead, nil, false},
		{"a root that only shares the beginning of the name", dead, []string{filepath.Join(spool, "outbox.de")}, false},
		{"the directory itself is a root", dead, []string{dead}, true},
		{"a trailing slash on the root", dead, []string{spool + "/"}, true},
		{"a trailing slash on the directory", dead + "/", []string{spool}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := insideStorageRoots(tc.dir, tc.roots); got != tc.want {
				t.Fatalf("insideStorageRoots(%q, %q) = %v; want %v", tc.dir, tc.roots, got, tc.want)
			}
		})
	}
}

func TestOutboxScheduleOf(t *testing.T) {
	cases := []struct {
		name    string
		data    string
		readErr error
		want    outboxRetry
	}{
		{"a schedule with final refusals", `{"attempts":3,"next_attempt_at":1700000060,"refusals":2}`, nil,
			outboxRetry{Attempts: 3, NextAttemptAt: 1700000060, Refusals: 2}},
		{"a schedule without final refusals", `{"attempts":1,"next_attempt_at":1700000020}`, nil,
			outboxRetry{Attempts: 1, NextAttemptAt: 1700000020}},
		{"a schedule followed by other bytes", "{\"attempts\":2}\n{\"attempts\":9}", nil,
			outboxRetry{Attempts: 2}},
		{"an empty schedule", `{}`, nil, outboxRetry{}},
		{"not JSON", `{broken`, nil, outboxRetry{}},
		{"an empty file", ``, nil, outboxRetry{}},
		{"bytes that could not be read", `{"attempts":9,"refusals":9}`, fmt.Errorf("read: input/output error"), outboxRetry{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := outboxScheduleOf([]byte(tc.data), tc.readErr); got != tc.want {
				t.Fatalf("outboxScheduleOf(%q, %v) = %+v; want %+v", tc.data, tc.readErr, got, tc.want)
			}
		})
	}
}

func TestOutboxEntryID(t *testing.T) {
	const regular, directory, symlink = fs.FileMode(0), fs.ModeDir, fs.ModeSymlink
	cases := []struct {
		name      string
		entryName string
		entryType fs.FileMode
		wantID    string
		wantOK    bool
	}{
		{"a receipt", "ot1.YQ.t1_1_abc.json", regular, "ot1.YQ.t1_1_abc", true},
		{"a retry schedule", "ot1.YQ.t1_1_abc.retry", regular, "", false},
		{"no suffix", "json", regular, "", false},
		{"an empty ID", ".json", regular, "", false},
		{"a dot", "..json", regular, "", false},
		{"a directory that looks like a receipt", "a.json", directory, "", false},
		{"a symlink that looks like a receipt", "a.json", symlink, "", false},
		{"a separator inside the ID", "a/b.json", regular, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, ok := outboxEntryID(tc.entryName, tc.entryType)
			if id != tc.wantID || ok != tc.wantOK {
				t.Fatalf("outboxEntryID(%q, %v) = %q, %v; want %q, %v", tc.entryName, tc.entryType, id, ok, tc.wantID, tc.wantOK)
			}
		})
	}
}

func TestDecodeOutboxEntry(t *testing.T) {
	cases := []struct {
		name string
		data string
		want bool
	}{
		{"the receipt stored under the ID", `{"attempts":0,"next_attempt_at":0,"created_at":7,"job_id":"job-1","payload":{"id":"job-1","result":{"stdout":"ok"}}}`, true},
		{"not JSON", `{broken`, false},
		{"an envelope of another job", `{"job_id":"job-2","payload":{"id":"job-1","result":{}}}`, false},
		{"a payload of another job", `{"job_id":"job-1","payload":{"id":"job-2","result":{}}}`, false},
		{"a payload that is not JSON", `{"job_id":"job-1","payload":"not an object"}`, false},
		{"a payload without an ID", `{"job_id":"job-1","payload":{"result":{}}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry, ok := decodeOutboxEntry([]byte(tc.data), "job-1")
			if ok != tc.want {
				t.Fatalf("decodeOutboxEntry = %v; want %v", ok, tc.want)
			}
			if tc.want && entry.JobID != "job-1" {
				t.Fatalf("decoded job ID = %q", entry.JobID)
			}
		})
	}
}

func TestOutboxRemembered(t *testing.T) {
	const size, modTime = 2665, 1_700_000_000_000_000_000
	remembered := outboxChecked{size: size, modTime: modTime, own: true}
	cases := []struct {
		name       string
		remembered outboxChecked
		size       int64
		modTime    int64
		want       bool
	}{
		{"the same file", remembered, size, modTime, true},
		{"a file of another size", remembered, size + 1, modTime, false},
		{"a file written again", remembered, size, modTime + 1, false},
		{"a file of another size written again", remembered, size - 1, modTime - 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := outboxRemembered(tc.remembered, tc.size, tc.modTime); got != tc.want {
				t.Fatalf("outboxRemembered(%+v, %d, %d) = %v; want %v", tc.remembered, tc.size, tc.modTime, got, tc.want)
			}
		})
	}
}

func TestOutboxInspect(t *testing.T) {
	cases := []struct {
		name       string
		data       string
		readErr    error
		wantOwn    bool
		wantLooked bool
	}{
		{"a receipt of this executor", `{"job_id":"job-1","payload":{"id":"job-1","result":{"stdout":"ok"}}}`, nil, true, true},
		{"an envelope of another job", `{"job_id":"job-2","payload":{"id":"job-1","result":{}}}`, nil, false, true},
		{"a file that is not JSON", `{broken`, nil, false, true},
		{"a file that could not be read", ``, fmt.Errorf("permission denied"), true, false},
		{"a file that disappeared", ``, fs.ErrNotExist, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			own, looked := outboxInspect([]byte(tc.data), tc.readErr, "job-1")
			if own != tc.wantOwn || looked != tc.wantLooked {
				t.Fatalf("outboxInspect(…, %v) = own %v, looked %v; want %v, %v", tc.readErr, own, looked, tc.wantOwn, tc.wantLooked)
			}
		})
	}
}

func TestOutboxDue(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cases := []struct {
		name string
		next time.Time
		want bool
	}{
		{"a second ago", now.Add(-time.Second), false},
		{"this very second", now, false},
		{"a second ahead", now.Add(time.Second), true},
		{"an hour ahead", now.Add(time.Hour), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := outboxDue(tc.next.Unix(), now); got != tc.want {
				t.Fatalf("outboxDue(%v, %v) = %v; want %v", tc.next, now, got, tc.want)
			}
		})
	}
}

func TestOutboxFinallyRefused(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"a transport error", fmt.Errorf("connection refused"), false},
		{"a wrapped transport error", fmt.Errorf("post: %w", fmt.Errorf("timeout")), false},
		{"400: the receipt does not match the routed task", &hub.HTTPError{StatusCode: http.StatusBadRequest}, true},
		{"404: the Hub does not know the job", &hub.HTTPError{StatusCode: http.StatusNotFound}, true},
		{"409: the task was not dispatched", &hub.HTTPError{StatusCode: http.StatusConflict}, true},
		{"401: a refused credential", &hub.HTTPError{StatusCode: http.StatusUnauthorized}, false},
		{"403: the executor does not own the job", &hub.HTTPError{StatusCode: http.StatusForbidden}, false},
		{"413: the receipt is too large", &hub.HTTPError{StatusCode: http.StatusRequestEntityTooLarge}, false},
		{"429: too many requests", &hub.HTTPError{StatusCode: http.StatusTooManyRequests}, false},
		{"503: the Hub is unavailable", &hub.HTTPError{StatusCode: http.StatusServiceUnavailable}, false},
		{"a wrapped final refusal", fmt.Errorf("hub: %w", &hub.HTTPError{StatusCode: http.StatusNotFound}), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := outboxFinallyRefused(tc.err); got != tc.want {
				t.Fatalf("outboxFinallyRefused(%v) = %v; want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestOutboxRetryAfter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	refused := &hub.HTTPError{StatusCode: http.StatusNotFound}
	cases := []struct {
		name     string
		previous outboxRetry
		failure  error
		backoff  time.Duration
		want     outboxRetry
	}{
		{"the first final refusal", outboxRetry{}, refused, 10 * time.Second,
			outboxRetry{Attempts: 1, NextAttemptAt: now.Add(10 * time.Second).Unix(), Refusals: 1}},
		{"the fourth final refusal in a row", outboxRetry{Attempts: 3, Refusals: 3}, refused, 80 * time.Second,
			outboxRetry{Attempts: 4, NextAttemptAt: now.Add(80 * time.Second).Unix(), Refusals: 4}},
		{"the fifth final refusal in a row", outboxRetry{Attempts: 4, Refusals: 4}, refused, 160 * time.Second,
			outboxRetry{Attempts: 5, NextAttemptAt: now.Add(160 * time.Second).Unix(), Refusals: 5}},
		{"an unavailable Hub starts the count over", outboxRetry{Attempts: 4, Refusals: 4}, &hub.HTTPError{StatusCode: http.StatusServiceUnavailable}, 160 * time.Second,
			outboxRetry{Attempts: 5, NextAttemptAt: now.Add(160 * time.Second).Unix()}},
		{"a refused credential is not a refusal", outboxRetry{Attempts: 1}, &hub.HTTPError{StatusCode: http.StatusUnauthorized}, 20 * time.Second,
			outboxRetry{Attempts: 2, NextAttemptAt: now.Add(20 * time.Second).Unix()}},
		{"a transport error starts the count over", outboxRetry{Attempts: 9, Refusals: 2}, fmt.Errorf("timeout"), 600 * time.Second,
			outboxRetry{Attempts: 10, NextAttemptAt: now.Add(600 * time.Second).Unix()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := outboxRetryAfter(tc.previous, tc.failure, tc.backoff, now)
			if got != tc.want {
				t.Fatalf("outboxRetryAfter(%+v, %v, %v, %v) = %+v; want %+v", tc.previous, tc.failure, tc.backoff, now, got, tc.want)
			}
		})
	}
}

func TestOutboxKeptAside(t *testing.T) {
	cases := []struct {
		name     string
		schedule outboxRetry
		want     bool
	}{
		{"four final refusals", outboxRetry{Attempts: 4, Refusals: 4}, false},
		{"five final refusals", outboxRetry{Attempts: 5, Refusals: 5}, true},
		{"more than five", outboxRetry{Attempts: 9, Refusals: 7}, true},
		{"many attempts without a final refusal", outboxRetry{Attempts: 20}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := outboxKeptAside(tc.schedule); got != tc.want {
				t.Fatalf("outboxKeptAside(%+v) = %v; want %v", tc.schedule, got, tc.want)
			}
		})
	}
}

func TestOutboxHoldsDrain(t *testing.T) {
	cases := []struct {
		name     string
		attempts int
		age      time.Duration
		own      bool
		want     bool
	}{
		{"a receipt not yet tried", 0, 0, true, true},
		{"after four failed deliveries", 4, time.Minute, true, true},
		{"after five failed deliveries", 5, time.Minute, true, false},
		{"one second short of the age bound", 0, outboxGiveUpAge - time.Second, true, true},
		{"as old as the age bound", 0, outboxGiveUpAge, true, false},
		{"not a receipt of this executor", 0, 0, false, false},
		{"not a receipt, tried often and old", 9, time.Hour, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := outboxHoldsDrain(tc.attempts, tc.age, tc.own)
			if got != tc.want {
				t.Fatalf("outboxHoldsDrain(%d, %v, %v) = %v; want %v", tc.attempts, tc.age, tc.own, got, tc.want)
			}
		})
	}
}

func TestOutboxKeptAsideNames(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cases := []struct {
		name     string
		existing map[string]bool
		wantKept string
	}{
		{"nothing kept aside yet", map[string]bool{}, "job-1.json"},
		{"only other receipts", map[string]bool{"other.json": true, "other.undeliverable": true}, "job-1.json"},
		{"the original is kept aside", map[string]bool{"job-1.json": true, "job-1.undeliverable": true}, "job-1.1700000000.json"},
		{"only the original's record is left", map[string]bool{"job-1.undeliverable": true}, "job-1.json"},
		{"one copy kept aside in the same second", map[string]bool{"job-1.json": true, "job-1.1700000000.json": true}, "job-1.1700000000.2.json"},
		{"two copies kept aside in the same second", map[string]bool{"job-1.json": true, "job-1.1700000000.json": true, "job-1.1700000000.2.json": true}, "job-1.1700000000.3.json"},
		{"the stamped name has a record only", map[string]bool{"job-1.json": true, "job-1.1700000000.undeliverable": true}, "job-1.1700000000.json"},
		{"a copy of another second is kept aside", map[string]bool{"job-1.1699999999.json": true, "job-1.1699999999.undeliverable": true}, "job-1.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept, record := outboxKeptAsideNames("job-1", now, tc.existing)
			wantRecord := kept[:len(kept)-len(".json")] + ".undeliverable"
			if kept != tc.wantKept || record != wantRecord {
				t.Fatalf("outboxKeptAsideNames = %q, %q; want %q, %q", kept, record, tc.wantKept, wantRecord)
			}
			if tc.existing[kept] {
				t.Fatalf("the name %q is already taken", kept)
			}
		})
	}
}

func TestOutboxKeptAsideRecord(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	schedule := outboxRetry{Attempts: 5, Refusals: 5}
	cases := []struct {
		name    string
		failure error
		status  int
	}{
		{"a final refusal", &hub.HTTPError{StatusCode: http.StatusNotFound}, http.StatusNotFound},
		{"a wrapped final refusal", fmt.Errorf("hub: %w", &hub.HTTPError{StatusCode: http.StatusBadRequest}), http.StatusBadRequest},
		{"a transport error", fmt.Errorf("timeout"), 0},
		{"no error", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := outboxKeptAsideReceipt{Status: tc.status, Attempts: 5, Refusals: 5, KeptAsideAt: now.Unix()}
			if got := outboxKeptAsideRecord(tc.failure, schedule, now); got != want {
				t.Fatalf("outboxKeptAsideRecord(%v) = %+v; want %+v", tc.failure, got, want)
			}
		})
	}
}
