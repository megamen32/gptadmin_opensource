package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func TestQueueOfferRecoverAfterLostAccept(t *testing.T) {
	dir := t.TempDir()
	var accepted, results atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/accept") {
			if accepted.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/result") {
			var out hub.TaskResult
			_ = json.NewDecoder(r.Body).Decode(&out)
			if out.Error != nil {
				t.Errorf("result failed: %v", out.Error)
			}
			results.Add(1)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	cfg := Config{Name: "host", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: srv.URL, DefaultCwd: dir, ExecTimeout: 3}
	s := New(cfg)
	q := hub.QueueJob{ID: "job", OperationID: strings.Repeat("a", 64), DurableOffer: true, Cmd: "printf x >> effect", Cwd: dir}
	if err := s.stageQueueOffer(q); err != nil {
		t.Fatal(err)
	}
	s.recoverQueueOffers(context.Background())
	s.Close()
	next := New(cfg)
	defer next.Close()
	next.recoverQueueOffers(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "effect")); err == nil && results.Load() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	data, err := os.ReadFile(filepath.Join(dir, "effect"))
	if err != nil || string(data) != "x" || results.Load() != 1 {
		t.Fatalf("effect=%q results=%d err=%v", data, results.Load(), err)
	}
	// The result reaches the Hub before the dispatch acknowledges it in the
	// journal. Let that write finish: removing the temporary directory while
	// it is in flight fails the cleanup with ENOTEMPTY on APFS.
	deadline = time.Now().Add(5 * time.Second)
	for busy := true; busy; {
		next.callbackMu.Lock()
		busy = next.operationCallbacks != 0
		next.callbackMu.Unlock()
		if busy && time.Now().After(deadline) {
			t.Fatal("dispatch did not settle after delivering its result")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestQueueOfferDoesNotPersistSecretsAsPlaintext(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	q := hub.QueueJob{ID: "job", OperationID: strings.Repeat("a", 64), DurableOffer: true, Cmd: "echo confidential-sentinel", Env: map[string]string{"KEY": "secret-sentinel"}}
	if err := s.stageQueueOffer(q); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(s.cfg.OutboxDir, ".handoff", "job.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "confidential-sentinel") || strings.Contains(string(data), "secret-sentinel") {
		t.Fatal("handoff stores executable secrets as plaintext")
	}
}

func TestLocalDrainCancellationSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Name: "local", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")}
	s := New(cfg)
	defer s.Close()
	name, identity, err := s.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	q := hub.QueueJob{ID: "job", ToolName: "shell_exec", OperationID: strings.Repeat("a", 64), DurableOffer: true,
		Cmd: "echo private-input", Record: &hub.HistoryRow{ID: "job", Metadata: json.RawMessage(`{"id":"job"}`)}}
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	if s.StageLocalDrain(name, "wrong", raw) == nil {
		t.Fatal("accepted handoff for another executor")
	}
	if err := s.StageLocalDrain(name, identity["fingerprint"], raw); err != nil {
		t.Fatal(err)
	}
	seen := 0
	visit := func(n, fingerprint, operation string, meta []byte) {
		if n != name || fingerprint != identity["fingerprint"] || operation != q.OperationID || string(meta) != string(q.Record.Metadata) {
			t.Fatal("route identity changed or command leaked")
		}
		seen++
	}
	s.LocalDrainRoutes(visit)
	if seen != 1 {
		t.Fatal("missing staged route")
	}
	if err := s.CancelLocalDrain(q.ID); err != nil {
		t.Fatal(err)
	}
	next := New(cfg)
	defer next.Close()
	next.LocalDrainRoutes(visit)
	if seen != 1 {
		t.Fatal("cancelled route restored")
	}
}

func TestHandoffUsesExistingAggregateReplayCapacity(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	if err := os.MkdirAll(filepath.Join(s.cfg.OutboxDir, ".replay"), 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < duplicateOutboxLimit; i++ {
		if err := os.WriteFile(filepath.Join(s.cfg.OutboxDir, ".replay", fmt.Sprintf("%d.json", i)), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	err := s.stageQueueOffer(hub.QueueJob{ID: "job", OperationID: strings.Repeat("a", 64), DurableOffer: true})
	if !errors.Is(err, errDispatchBusy) {
		t.Fatalf("accepted beyond shared capacity: %v", err)
	}
}

func TestHandoffRejectsOfferBeyondExistingReceiptBudget(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	q := hub.QueueJob{ID: "job", OperationID: strings.Repeat("a", 64), DurableOffer: true, Cmd: strings.Repeat("x", maxOfferBytes)}
	if err := s.stageQueueOffer(q); err == nil {
		t.Fatal("oversized offer consumed an unbounded retry slot")
	}
}

func TestHandoffOfferByteBoundary(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	q := hub.QueueJob{ID: "job", OperationID: strings.Repeat("a", 64), DurableOffer: true}
	raw, err := s.sealOffer(q)
	if err != nil {
		t.Fatal(err)
	}
	q.Cmd = strings.Repeat("x", maxOfferBytes-len(raw))
	raw, err = s.sealOffer(q)
	if err != nil {
		t.Fatal(err)
	}
	for len(raw) > maxOfferBytes {
		q.Cmd = q.Cmd[:len(q.Cmd)-1]
		raw, err = s.sealOffer(q)
		if err != nil {
			t.Fatal(err)
		}
	}
	for len(raw) < maxOfferBytes {
		q.Cmd += "x"
		raw, err = s.sealOffer(q)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.stageQueueOffer(q); err != nil {
		t.Fatal("exact limit rejected", err)
	}
	q.ID = "next"
	q.Cmd += "x"
	if err := s.stageQueueOffer(q); !errors.Is(err, errOfferTooLarge) {
		t.Fatal("over limit accepted", err)
	}
}

func TestUnknownReceiptDoesNotDestroyDurableHandoff(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	q := hub.QueueJob{ID: "job", OperationID: strings.Repeat("a", 64), DurableOffer: true, Cmd: "echo once"}
	if err := s.stageQueueOffer(q); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.cfg.OutboxDir, ".handoff", "job.json")
	if _, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	}
	// Make receipt persistence fail deterministically, even after the command exits.
	if err := os.Mkdir(filepath.Join(s.cfg.OutboxDir, q.ID+".json"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.startPolledJob(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	s.callbackWG.Wait()
	if _, err := os.Stat(path); err != nil {
		t.Fatal("accepted offer lost before receipt", err)
	}
}

// Hub repeats env inside the original arguments, so a 10 KB variable used to
// exceed the whole envelope and the command was refused before it started.
func TestHandoffKeepsOrdinaryEnvironment(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	offer := func(id string, size int) hub.QueueJob {
		value := strings.Repeat("x", size)
		return hub.QueueJob{ID: id, OperationID: strings.Repeat("a", 64), DurableOffer: true, ToolName: "shell_exec", Cmd: "true",
			Env: map[string]string{"BIG": value}, Arguments: map[string]any{"cmd": "true", "env": map[string]any{"BIG": value}}}
	}
	for id, size := range map[string]int{"ten": 10 << 10, "large": 200 << 10} {
		if err := s.stageQueueOffer(offer(id, size)); err != nil {
			t.Fatalf("env of %d bytes refused: %v", size, err)
		}
	}
	if err := s.stageQueueOffer(offer("huge", maxOfferBytes)); !errors.Is(err, errOfferTooLarge) {
		t.Fatalf("unbounded env accepted: %v", err)
	}
}

// The Hub admits 1 MiB of stdin; JSON escaping makes it six times larger.
func TestHandoffKeepsAdmittedInput(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")})
	defer s.Close()
	for id, stdin := range map[string]string{"plain": strings.Repeat("x", 1<<20), "escaped": strings.Repeat("<", 1<<20)} {
		q := hub.QueueJob{ID: id, OperationID: strings.Repeat("a", 64), DurableOffer: true, ToolName: "shell_exec",
			Arguments: map[string]any{"argv": []any{"cat"}, "stdin": stdin}}
		if err := s.stageQueueOffer(q); err != nil {
			t.Fatalf("%s stdin refused: %v", id, err)
		}
		stored, err := s.readOffer(filepath.Join(s.cfg.OutboxDir, ".handoff", id+".json"), id)
		if err != nil || stored.Arguments["stdin"] != stdin {
			t.Fatalf("%s stdin changed in storage: %v", id, err)
		}
	}
}
