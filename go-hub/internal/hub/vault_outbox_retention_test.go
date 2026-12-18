package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVaultOutboxRetainsUnacknowledgedAndExpiresReceipts(t *testing.T) {
	s := newSecretTestServer(t)
	s.mu.Lock()
	s.settings.Values["completed_job_retention_hours"] = 1
	s.mu.Unlock()
	old := float64(time.Now().Add(-2 * time.Hour).Unix())
	if err := s.withTaskDatabase(func(tx *taskTransaction) error {
		for _, q := range []string{
			`CREATE TABLE IF NOT EXISTS vault_outbox(event_id TEXT PRIMARY KEY, created REAL NOT NULL, payload BLOB NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS vault_delivery_receipts(event_id TEXT NOT NULL, writer TEXT NOT NULL, PRIMARY KEY(event_id,writer))`,
		} {
			if _, err := tx.tx.Exec(q); err != nil {
				return err
			}
		}
		if _, err := tx.tx.Exec(`INSERT INTO vault_outbox VALUES('ack',?,?),('pending',?,?)`, old, `{"outcome":"completed"}`, old, `{"outcome":"completed"}`); err != nil {
			return err
		}
		_, err := tx.tx.Exec(`INSERT INTO vault_delivery_receipts VALUES('ack',?)`, sha256Hex([]byte("current-writer")))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.flushVaultOutbox(&http.Client{Timeout: time.Second}, "http://127.0.0.1:1", "current-writer")
	if err := s.withTaskDatabase(func(tx *taskTransaction) error {
		var ack, pending, receipts int
		if err := tx.tx.QueryRow(`SELECT count(*) FROM vault_outbox WHERE event_id='ack'`).Scan(&ack); err != nil {
			return err
		}
		if err := tx.tx.QueryRow(`SELECT count(*) FROM vault_outbox WHERE event_id='pending'`).Scan(&pending); err != nil {
			return err
		}
		if err := tx.tx.QueryRow(`SELECT count(*) FROM vault_delivery_receipts`).Scan(&receipts); err != nil {
			return err
		}
		if ack != 0 || pending != 1 || receipts != 0 {
			t.Errorf("retention: acknowledged=%d pending=%d receipts=%d", ack, pending, receipts)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVaultOutboxReplaysRetainedTerminalEventToNewWriter(t *testing.T) {
	sender := newSecretTestServer(t)
	writer := newSecretTestServer(t)
	sender.mu.Lock()
	sender.settings.Values["completed_job_retention_hours"] = 1
	sender.mu.Unlock()

	id := strings.Repeat("a", 64)
	record := vaultUseRecord{
		Remote: true, IDs: []string{id}, Actor: strings.Repeat("b", 64),
		Destination: strings.Repeat("c", 64), Command: strings.Repeat("d", 64),
		Operation: strings.Repeat("e", 64), Method: "environment", Outcome: "completed",
		Started: float64(time.Now().Add(-2 * time.Hour).Unix()),
	}
	payload, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.withTaskDatabase(func(tx *taskTransaction) error {
		for _, q := range []string{
			`CREATE TABLE vault_outbox(event_id TEXT PRIMARY KEY, created REAL NOT NULL, payload BLOB NOT NULL)`,
			`CREATE TABLE vault_delivery_receipts(event_id TEXT NOT NULL, writer TEXT NOT NULL, PRIMARY KEY(event_id,writer))`,
		} {
			if _, err := tx.tx.Exec(q); err != nil {
				return err
			}
		}
		if _, err := tx.tx.Exec(`INSERT INTO vault_outbox VALUES('event',?,?)`, record.Started, payload); err != nil {
			return err
		}
		_, err := tx.tx.Exec(`INSERT INTO vault_delivery_receipts VALUES('event',?)`, sha256Hex([]byte("retired-writer")))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The receipt belongs to the old writer's local database, not to the
	// replacement. Temporary unavailability must not delete the replay copy.
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	sender.flushVaultOutbox(unavailable.Client(), unavailable.URL, "replacement")
	assertPending := func(want int) {
		t.Helper()
		if err := sender.withTaskDatabase(func(tx *taskTransaction) error {
			var count int
			if err := tx.tx.QueryRow("SELECT count(*) FROM vault_outbox").Scan(&count); err != nil {
				return err
			}
			if count != want {
				t.Errorf("pending=%d, want %d", count, want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertPending(1)
	replacement := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got vaultUseRecord
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := writer.putIndependentVaultUse("member", got, 24); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"accepted": true, "storage": "independent-v1"})
	}))
	defer replacement.Close()
	sender.flushVaultOutbox(replacement.Client(), replacement.URL, "replacement")
	sender.flushVaultOutbox(replacement.Client(), replacement.URL, "replacement")
	assertPending(0)
	rows, err := writer.independentVaultHistory(id)
	if err != nil || len(rows) != 1 || rows[0].Outcome != "completed" {
		t.Fatalf("replacement's independent audit history = %v, %v; want one completed event", rows, err)
	}
}
