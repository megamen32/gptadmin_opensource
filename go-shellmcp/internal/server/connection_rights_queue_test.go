package server

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
)

// A Hub stand-in with no way to answer a question about access: it serves only
// queue offers, idle replies and receipts. Everything the executor decides, it
// decides from the signed record in the offer and its own disk.
type rightsHub struct {
	t       *testing.T
	mu      sync.Mutex
	offers  []map[string]any
	idle    map[string]any
	results map[string]map[string]any
	polls   []string
	server  *httptest.Server
}

func newRightsHub(t *testing.T) *rightsHub {
	h := &rightsHub{t: t, results: map[string]map[string]any{}, idle: map[string]any{}}
	h.server = httptest.NewServer(h)
	t.Cleanup(h.server.Close)
	return h
}

func (h *rightsHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/durable-capability"):
		_, _ = w.Write([]byte(`{"durable_accept":1}`))
	case r.Method == http.MethodGet:
		h.polls = append(h.polls, r.URL.Query().Get(connectionrights.Capability))
		if len(h.offers) == 0 {
			time.Sleep(5 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{"runtime_settings": h.idle})
			return
		}
		offer := h.offers[0]
		h.offers = h.offers[1:]
		_ = json.NewEncoder(w).Encode(offer)
	case strings.HasSuffix(r.URL.Path, "/result"):
		var result map[string]any
		_ = json.NewDecoder(r.Body).Decode(&result)
		h.results[result["id"].(string)] = result
		w.WriteHeader(http.StatusNoContent)
	default:
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
}

func (h *rightsHub) offer(id string, fields map[string]any) map[string]any {
	h.t.Helper()
	offer := map[string]any{"id": id, "tool_name": "shell_exec", "timeout": 10}
	for key, value := range fields {
		offer[key] = value
	}
	h.mu.Lock()
	h.offers = append(h.offers, offer)
	h.mu.Unlock()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		h.mu.Lock()
		result := h.results[id]
		h.mu.Unlock()
		if result != nil {
			return result
		}
	}
	h.t.Fatalf("no receipt for %s", id)
	return nil
}

type rightsFixture struct {
	t       *testing.T
	hub     *rightsHub
	dir     string
	signer  ed25519.PrivateKey
	subject connectionrights.Subject
}

func newRightsFixture(t *testing.T) *rightsFixture {
	signer, err := connectionrights.SigningKey("fixture token secret")
	if err != nil {
		t.Fatal(err)
	}
	return &rightsFixture{t: t, hub: newRightsHub(t), dir: t.TempDir(), signer: signer,
		subject: connectionrights.SubjectOf(connectionrights.KindOAuth, "chat")}
}

func (f *rightsFixture) start(key string) (stop func()) {
	f.t.Helper()
	state := filepath.Join(f.dir, "state")
	s := New(Config{Name: "machine-a", HubURL: f.hub.server.URL, QueueEnabled: true, QueueTimeout: 1, ExecTimeout: 10, LogLimit: 4096,
		IdentityDir: state, SpillDir: filepath.Join(f.dir, "spill"), OutboxDir: filepath.Join(f.dir, "outbox"),
		DefaultCwd: f.dir, DefaultHome: f.dir, DisableSelfUpdate: true, ConnectionRightsKey: key})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.queueLoop(ctx) }()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); <-done; s.StopCallbacks(); s.Close() }) }
	f.t.Cleanup(stop)
	return stop
}

func (f *rightsFixture) key() string {
	return connectionrights.EncodeKey(f.signer.Public().(ed25519.PublicKey))
}

func (f *rightsFixture) record(version uint64, until time.Duration, machines ...string) connectionrights.Record {
	f.t.Helper()
	record, err := connectionrights.Issue(f.signer, f.subject, version, machines, time.Now().Add(until))
	if err != nil {
		f.t.Fatal(err)
	}
	return record
}

// run sends one marker command and reports its error code and whether it ran.
func (f *rightsFixture) run(id string, durable bool, record any) (string, bool) {
	f.t.Helper()
	marker := filepath.Join(f.dir, id)
	fields := map[string]any{"cmd": "echo run >> " + marker}
	if record != nil {
		fields[connectionrights.Field] = record
	}
	if durable {
		fields["operation_id"], fields["durable_offer"] = strings.Repeat("0", 60)+id[len(id)-4:], true
	}
	result := f.hub.offer(id, fields)
	data, _ := os.ReadFile(marker)
	if n := strings.Count(string(data), "run"); n > 1 {
		f.t.Fatalf("%s ran %d times", id, n)
	}
	failure, _ := result["error"].(map[string]any)
	code, _ := failure["code"].(string)
	if code != "" && failure["executed"] != false {
		f.t.Fatalf("%s refusal does not say that nothing ran: %v", id, failure)
	}
	if code == "" && len(data) == 0 {
		f.t.Logf("%s result: %v", id, result)
	}
	return code, len(data) != 0
}

func (f *rightsFixture) expect(id string, durable bool, record any, code string) {
	f.t.Helper()
	got, ran := f.run(id, durable, record)
	if got != code || ran != (code == "") {
		f.t.Fatalf("%s: code=%q ran=%v, want code=%q", id, got, ran, code)
	}
}

func TestQueuedCommandNeedsLiveSignedAccess(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "durable"}[durable], func(t *testing.T) {
			f := newRightsFixture(t)
			stop := f.start(f.key())
			granted := f.record(1, time.Hour, "machine-a")
			f.expect("job-0001", durable, granted, "")
			f.expect("job-0002", durable, nil, "access_rights_missing")
			f.expect("job-0003", durable, f.record(2, time.Hour, "machine-b"), "access_machine_denied")
			f.expect("job-0004", durable, f.record(3, time.Hour, "*"), "")
			forged, err := connectionrights.SigningKey("another secret")
			if err != nil {
				t.Fatal(err)
			}
			foreign, err := connectionrights.Issue(forged, f.subject, 9, []string{"*"}, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			f.expect("job-0005", durable, foreign, "access_rights_invalid")
			changed := f.record(4, time.Hour, "machine-a")
			changed.Record.Version = 40
			f.expect("job-0006", durable, changed, "access_rights_invalid")
			f.expect("job-0007", durable, f.record(5, -time.Second, "machine-a"), "access_rights_expired")
			f.expect("job-0008", durable, f.record(6, time.Hour), "access_revoked")
			// A Hub that missed the revocation still holds the older grant.
			f.expect("job-0009", durable, granted, "access_revoked")
			stop()
			f.start(f.key())
			f.expect("job-0010", durable, granted, "access_revoked")
			f.expect("job-0011", durable, f.record(7, time.Hour, "machine-a"), "")
		})
	}
}

func TestIdleExecutorLearnsRevocation(t *testing.T) {
	f := newRightsFixture(t)
	f.start(f.key())
	granted := f.record(1, time.Hour, "machine-a")
	f.expect("job-0001", true, granted, "")
	revocation, err := connectionrights.Encode(f.record(2, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	f.hub.mu.Lock()
	f.hub.idle[connectionrights.UpdatesField] = []any{"broken", string(revocation)}
	f.hub.polls = nil
	f.hub.mu.Unlock()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		f.hub.mu.Lock()
		polled := len(f.hub.polls)
		f.hub.mu.Unlock()
		if polled > 2 {
			break
		}
	}
	f.expect("job-0002", true, granted, "access_revoked")
}

func TestExecutorWithoutKeyKeepsPreviousAdmission(t *testing.T) {
	f := newRightsFixture(t)
	f.start("")
	f.expect("job-0001", true, nil, "")
	f.expect("job-0002", true, f.record(1, time.Hour), "")
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	for _, capability := range f.hub.polls {
		if capability != "" {
			t.Fatal("an executor without a key asked for signed access")
		}
	}
}

func TestExecutorWithUnusableKeyRefusesQueue(t *testing.T) {
	f := newRightsFixture(t)
	f.start("not-a-key")
	f.expect("job-0001", true, f.record(1, time.Hour, "*"), "access_rights_unavailable")
}

func TestParallelCommandsDoNotRefuseEachOther(t *testing.T) {
	f := newRightsFixture(t)
	f.start(f.key())
	const commands = 24
	var wait sync.WaitGroup
	for i := range commands {
		wait.Add(1)
		go func() {
			defer wait.Done()
			id := fmt.Sprintf("job-%04x", i)
			result := f.hub.offer(id, map[string]any{"cmd": "true", connectionrights.Field: f.record(uint64(1+i%3), time.Hour, "machine-a"),
				"operation_id": strings.Repeat("1", 60) + id[len(id)-4:], "durable_offer": true})
			if failure, _ := result["error"].(map[string]any); failure != nil {
				t.Errorf("%s: %v", id, failure)
			}
		}()
	}
	wait.Wait()
}
