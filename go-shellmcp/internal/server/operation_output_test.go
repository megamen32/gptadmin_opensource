package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func TestOperationReplayKeepsOriginalOutputProtection(t *testing.T) {
	got := make(chan hub.TaskResult, 2)
	owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out hub.TaskResult
		if json.NewDecoder(r.Body).Decode(&out) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got <- out
		_ = json.NewEncoder(w).Encode(map[string]any{"id": out.ID, "ok": true})
	}))
	defer owner.Close()
	dir := t.TempDir()
	cfg := Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), HubURL: owner.URL}
	cfg.OutputFilter = func(id string, _ ...[]byte) (func(string, bool) (string, int), func(any) (any, error), error) {
		if id == "first" {
			return nil, func(any) (any, error) { return "masked", nil }, nil
		}
		return nil, nil, nil
	}
	for _, id := range []string{"first", "retry"} {
		s := New(cfg)
		s.performOperation(strings.Repeat("a", 64), hub.TaskResult{ID: id}, "input", func() hub.TaskResult {
			if id != "first" {
				t.Fatal("retry executed twice")
			}
			return hub.TaskResult{ID: id, Result: "synthetic-private-output"}
		})
		s.Close()
		select {
		case out := <-got:
			if out.ID != id || out.Result != "masked" {
				t.Fatalf("%s did not receive protected output", id)
			}
		default:
			t.Fatalf("missing %s receipt", id)
		}
	}
}
