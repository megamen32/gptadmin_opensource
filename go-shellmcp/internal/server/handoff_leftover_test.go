package server

import (
	"context"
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

// The offer is removed after the answer, so a crash between them leaves it
// behind. The next daemon must remove it and not run the command again.
func TestLeftoverOfferOfFinishedCommandDoesNotRunAgain(t *testing.T) {
	dir := t.TempDir()
	var results atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/result") {
			results.Add(1)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	cfg := Config{Name: "host", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: srv.URL, DefaultCwd: dir, ExecTimeout: 3}
	q := hub.QueueJob{ID: "job", OperationID: strings.Repeat("a", 64), DurableOffer: true, Cmd: "printf x >> effect", Cwd: dir}
	settle := func(s *Server) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			s.callbackMu.Lock()
			busy := s.operationCallbacks != 0
			s.callbackMu.Unlock()
			if _, err := os.Stat(filepath.Join(dir, "effect")); err == nil && !busy && results.Load() > 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the command did not finish")
			}
		}
	}
	s := New(cfg)
	if err := s.stageQueueOffer(q); err != nil {
		t.Fatal(err)
	}
	offer := filepath.Join(cfg.OutboxDir, ".handoff", "job.json")
	kept, err := os.ReadFile(offer)
	if err != nil {
		t.Fatal(err)
	}
	s.recoverQueueOffers(context.Background())
	settle(s)
	s.Close()
	if err := os.WriteFile(offer, kept, 0600); err != nil {
		t.Fatal(err)
	}
	next := New(cfg)
	defer next.Close()
	next.recoverQueueOffers(context.Background())
	settle(next)
	if data, err := os.ReadFile(filepath.Join(dir, "effect")); err != nil || string(data) != "x" {
		t.Errorf("the command ran again: %q %v", data, err)
	}
	if _, err := os.Stat(offer); !os.IsNotExist(err) {
		t.Errorf("the leftover offer was kept: %v", err)
	}
}
