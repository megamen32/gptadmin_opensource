package hub

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestChildEffectDeclarationDoesNotBecomeNativeEvidence(t *testing.T) {
	const key = "io.gptadmin/effect"
	callerUI := map[string]any{"phase": "available"}
	// Simulate harmless declaration metadata received with a child catalog.
	// External annotations may inform display, not authorize native replay.
	trace := map[string]any{"examples/fixture": callerUI}
	for _, class := range []string{"unknown", "idempotent", "transactional"} {
		t.Run(class, func(t *testing.T) {
			providerMeta := map[string]any{
				key: map[string]any{"class": class, "requires_ordered_coordinator": true,
					"actions": map[string]any{"lookup": map[string]any{"class": class}}},
				"examples/fixture": callerUI,
			}
			external := map[string]any{"name": "fixture_lookup", "_meta": providerMeta}
			public := searchChildToolMaps([]any{external})
			if len(public) != 1 || firstString(public[0], "name") != "fixture_lookup" {
				t.Fatalf("ordinary child tool lost from catalog: %v", public)
			}
			if !reflect.DeepEqual(mapValue(public[0]["_meta"]), trace) {
				t.Fatalf("public tool changed neutral metadata or inherited native declaration: %v", public)
			}
			if native := mapValue(providerMeta[key]); native["class"] != class {
				t.Fatalf("catalog projection mutated cached child data: %v", native)
			}
		})
	}
}

func TestUnknownOutcomeReadsNeverReopenObservedEffect(t *testing.T) {
	config := Config{ConfigDir: t.TempDir()}
	counter := filepath.Join(t.TempDir(), "local-one-effect")
	if err := os.WriteFile(counter, []byte("effect applied once\n"), 0600); err != nil {
		t.Fatal(err)
	}
	request := func() *http.Request {
		return requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil),
			map[string]any{"client_id": "read-contract", "sub": "read-contract", "jti": "original"})
	}
	const id = "unknown-outcome-reconstructed"
	s := New(config)
	s.mu.Lock()
	s.shellJobs[id] = &shellJob{
		ID: id, ToolName: "file_transfer", Server: "disposable-fixture",
		Caller: taskCallerFromRequest(request()), Status: "failed",
		CreatedAt: nowFloat() - 3, StartedAt: nowFloat() - 2, DoneAt: nowFloat() - 1,
		Error: map[string]any{"code": "receipt_transport_lost"},
	}
	err := s.saveTaskStateLocked(id)
	s.mu.Unlock()
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	for generation := 1; generation <= 2; generation++ {
		t.Run(map[int]string{1: "original", 2: "reconstructed"}[generation], func(t *testing.T) {
			snapshot := func() ([]byte, int) {
				var payload []byte
				var total int
				err := s.withTaskReadDatabaseContext(context.Background(), func(tx *sql.Tx) error {
					if err := tx.QueryRow("SELECT payload FROM task_records WHERE kind='shell' AND key=?", id).Scan(&payload); err != nil {
						return err
					}
					return tx.QueryRow("SELECT count(*) FROM task_records WHERE kind='shell'").Scan(&total)
				})
				if err != nil {
					t.Fatal(err)
				}
				return payload, total
			}
			before, initial := snapshot()
			for i := 0; i < 3; i++ {
				result := mapValue(s.appsSDKCallRawForRequest(request(), "job",
					map[string]any{"id": id, "verify_outcome": true}))
				if len(result) != 2 || result["effect_outcome"] != "unknown" || result["status"] != "completed" {
					t.Fatalf("an uncertain effect must remain unknown without exposing other data: %v", result)
				}
			}
			after, total := snapshot()
			if !bytes.Equal(before, after) || total != initial {
				t.Fatalf("outcome read rewrote or reopened the persisted job")
			}
			effect, err := os.ReadFile(counter)
			if err != nil || string(effect) != "effect applied once\n" {
				t.Fatalf("effect fixture changed after reporting unknown: %q, %v", effect, err)
			}
		})
		s.Close()
		if generation == 1 {
			s = New(config)
		}
	}
}
