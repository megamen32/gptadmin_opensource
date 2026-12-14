package hub

import (
	"net/http"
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
		_, err := tx.tx.Exec(`INSERT INTO vault_delivery_receipts VALUES('ack','writer')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.flushVaultOutbox(&http.Client{Timeout: time.Second}, "http://127.0.0.1:1", "other-writer")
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
