package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func TestInvalidQueueEnvPersistsOnlySanitizedFailure(t *testing.T) {
	outbox := t.TempDir()
	newServer := func() *Server {
		return &Server{
			cfg:               Config{OutboxDir: outbox},
			callbackCancels:   map[string]context.CancelFunc{},
			callbackCancelled: map[string]bool{},
		}
	}
	s := newServer()
	q := hub.QueueJob{ID: "qa-malformed"}
	if err := s.rejectInvalidQueueEnvironment(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(outbox, q.ID+".json")
	body, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var row outboxReceipt
	var result struct {
		ID    string `json:"id"`
		Error struct {
			Code     string `json:"code"`
			Executed *bool  `json:"executed"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &row) != nil || json.Unmarshal(row.Payload, &result) != nil ||
		row.JobID != q.ID || result.ID != q.ID || result.Error.Code != "queue_invalid_env" ||
		result.Error.Executed == nil || *result.Error.Executed {
		t.Fatal("expected exactly one durable, non-executed failure receipt")
	}
	// A fresh server sees the saved receipt; the repeated poll must not replace it.
	if err := newServer().rejectInvalidQueueEnvironment(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	again, err := os.ReadFile(name)
	if err != nil || string(again) != string(body) {
		t.Fatal("a restarted executor must retain the original failure bytes")
	}
	entries, err := os.ReadDir(outbox)
	if err != nil || len(entries) != 1 {
		t.Fatal("the refusal touched another task")
	}
}

func TestInvalidDurableQueueEnvNeverFallsBackToLegacyReceipt(t *testing.T) {
	var paths []string
	c := hub.New("http://fixture.invalid", nil, "", "", "")
	c.LocalReceipt = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.WriteHeader(http.StatusNotFound) // mixed version; endpoint not installed
	})
	s := &Server{hub: c, cfg: Config{Name: "fixture", OutboxDir: t.TempDir()}}
	q := hub.QueueJob{ID: "qa-offer", DurableOffer: true, OperationID: "qa-operation"}
	if s.rejectInvalidQueueEnvironment(context.Background(), q) == nil ||
		len(paths) != 1 || !strings.HasSuffix(paths[0], "/reject-invalid-env") {
		t.Fatal("an unaccepted durable offer must never use the fallback receipt path")
	}
	entries, err := os.ReadDir(s.cfg.OutboxDir)
	if err != nil || len(entries) != 0 {
		t.Fatal("refusal was incorrectly recorded as a normal completed operation")
	}
}
