package hub

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const nodeVaultUsePath = "/admin/api/nodes/secret-use"

var errVaultOutboxFull = errors.New("secret audit backlog full")

type vaultUseRecord struct {
	Remote      bool     `json:"remote,omitempty"`
	IDs         []string `json:"ids"`
	Actor       string   `json:"actor"`
	Destination string   `json:"destination"`
	Command     string   `json:"command"`
	Method      string   `json:"method"`
	Operation   string   `json:"operation,omitempty"`
	Started     float64  `json:"started,omitempty"`
	Outcome     string   `json:"outcome"`
}

func (s *Server) snapshotVaultUse(r *http.Request) *vaultUseRecord {
	u := requestVaultUses(r)
	if u == nil || len(u.ids) == 0 {
		return nil
	}
	return &vaultUseRecord{Remote: s.effectiveAuthMode() == "reader", IDs: append([]string(nil), u.ids...), Actor: u.actor, Destination: u.destination, Command: u.command, Method: u.method}
}

// Refuse before disclosing the offer. Acceptance rechecks capacity in its transaction.
func (s *Server) offerAuditReadyLocked(w http.ResponseWriter, job *shellJob) bool {
	if job.VaultUse == nil || !job.VaultUse.Remote {
		return true
	}
	var count int
	err := s.withTaskReadDatabase(func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='vault_outbox')`).Scan(&exists); err != nil || !exists {
			return err
		}
		return tx.QueryRow(`SELECT count(*) FROM vault_outbox`).Scan(&count)
	})
	if err != nil || count >= s.hubSettingIntLocked("vault_outbox_max_events") {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "secret audit backlog unavailable; retry polling", "retryable": true, "executed": false})
		return false
	}
	return true
}

func (t *taskTransaction) enqueueVaultUse(p persistedShellTask) error {
	if p.VaultUse == nil || p.StartedAt <= 0 {
		return nil
	}
	status := vaultOutcome(p.Status, p.Result)
	if status != "running" && status != "completed" && status != "failed" && status != "cancelled" {
		return nil
	}
	v := *p.VaultUse
	v.Operation = sha256Hex([]byte(p.ID))
	v.Started = p.StartedAt
	v.Outcome = status
	if !validVaultUse(v, time.Now()) {
		return errors.New("invalid secret usage outbox record")
	}
	if !v.Remote {
		if _, err := t.tx.Exec("CREATE TABLE IF NOT EXISTS vault_last_use (vault_id TEXT PRIMARY KEY, tracking_since REAL NOT NULL, last_use REAL NOT NULL)"); err != nil {
			return err
		}
		for _, id := range v.IDs {
			if _, err := t.tx.Exec("INSERT INTO vault_last_use(vault_id,tracking_since,last_use) VALUES(?,?,?) ON CONFLICT(vault_id) DO UPDATE SET tracking_since=MIN(tracking_since,excluded.tracking_since),last_use=MAX(last_use,excluded.last_use)", id, v.Started, v.Started); err != nil {
				return err
			}
		}
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err = t.tx.Exec("CREATE TABLE IF NOT EXISTS vault_outbox (event_id TEXT PRIMARY KEY, created REAL NOT NULL, payload BLOB NOT NULL)"); err != nil {
		return err
	}
	key := sha256Hex([]byte(v.Operation))
	var previous []byte
	err = t.tx.QueryRow("SELECT payload FROM vault_outbox WHERE event_id=?", key).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		var count int
		if err := t.tx.QueryRow("SELECT count(*) FROM vault_outbox").Scan(&count); err != nil {
			return err
		}
		if t.vaultOutboxMax <= 0 || count >= t.vaultOutboxMax {
			return errVaultOutboxFull
		}
		_, err = t.tx.Exec("INSERT INTO vault_outbox(event_id,created,payload) VALUES(?,?,?)", key, nowFloat(), data)
		return err
	}
	if err != nil || bytes.Equal(previous, data) {
		return err
	}
	if _, err := t.tx.Exec("CREATE TABLE IF NOT EXISTS vault_delivery_receipts (event_id TEXT NOT NULL, writer TEXT NOT NULL, PRIMARY KEY(event_id,writer))"); err != nil {
		return err
	}
	if _, err := t.tx.Exec("DELETE FROM vault_delivery_receipts WHERE event_id=?", key); err != nil {
		return err
	}
	_, err = t.tx.Exec("UPDATE vault_outbox SET payload=? WHERE event_id=?", data, key)
	return err
}
func (s *Server) flushVaultOutbox(client *http.Client, writer, writerID string) {
	if s.taskDatabasePath() == "" || writerID == "" {
		return
	}
	type row struct {
		id   string
		body []byte
	}
	pending := []row{}
	writerKey := sha256Hex([]byte(writerID))
	s.mu.Lock()
	cutoff := float64(s.now().Unix() - int64(s.hubSettingIntLocked("completed_job_retention_hours"))*3600)
	s.mu.Unlock()
	err := s.withTaskDatabase(func(tx *taskTransaction) error {
		if _, err := tx.tx.Exec("CREATE TABLE IF NOT EXISTS vault_outbox (event_id TEXT PRIMARY KEY, created REAL NOT NULL, payload BLOB NOT NULL)"); err != nil {
			return err
		}
		if _, err := tx.tx.Exec("CREATE TABLE IF NOT EXISTS vault_delivery_receipts (event_id TEXT NOT NULL, writer TEXT NOT NULL, PRIMARY KEY(event_id,writer))"); err != nil {
			return err
		}
		// Audit databases are local to each writer. A former writer's receipt
		// must not discard the only copy the current writer still needs.
		if _, err := tx.tx.Exec(`DELETE FROM vault_outbox WHERE event_id IN (SELECT o.event_id FROM vault_outbox o WHERE o.created<? AND json_extract(CAST(o.payload AS TEXT),'$.outcome') IN ('completed','failed','cancelled') AND EXISTS (SELECT 1 FROM vault_delivery_receipts r WHERE r.event_id=o.event_id AND r.writer=?) ORDER BY o.created LIMIT 128)`, cutoff, writerKey); err != nil {
			return err
		}
		if _, err := tx.tx.Exec(`DELETE FROM vault_delivery_receipts WHERE NOT EXISTS (SELECT 1 FROM vault_outbox o WHERE o.event_id=vault_delivery_receipts.event_id)`); err != nil {
			return err
		}
		rows, err := tx.tx.Query("SELECT event_id,payload FROM vault_outbox WHERE NOT EXISTS (SELECT 1 FROM vault_delivery_receipts WHERE event_id=vault_outbox.event_id AND writer=?) ORDER BY created,event_id LIMIT 64", writerKey)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v row
			if err := rows.Scan(&v.id, &v.body); err != nil {
				return err
			}
			pending = append(pending, v)
		}
		return rows.Err()
	})
	if err != nil {
		return
	}
	for _, v := range pending {
		reply, err := postNodeJSON(client, strings.TrimRight(writer, "/")+nodeVaultUsePath, "Bearer "+s.memberNodeKey(), v.body, 1024)
		var receipt struct {
			Accepted bool   `json:"accepted"`
			Storage  string `json:"storage"`
		}
		if err != nil || json.Unmarshal(reply, &receipt) != nil || !receipt.Accepted || receipt.Storage != "independent-v1" {
			return
		}
		if err := s.withTaskDatabase(func(tx *taskTransaction) error {
			if _, err := tx.tx.Exec("DELETE FROM vault_delivery_receipts WHERE event_id=? AND writer<>?", v.id, writerKey); err != nil {
				return err
			}
			_, err := tx.tx.Exec("INSERT OR IGNORE INTO vault_delivery_receipts(event_id,writer) SELECT event_id,? FROM vault_outbox WHERE event_id=? AND payload=?", writerKey, v.id, v.body)
			return err
		}); err != nil {
			return
		}
	}
}
func validVaultUse(v vaultUseRecord, now time.Time) bool {
	if len(v.IDs) == 0 || len(v.IDs) > 128 || !vaultDigest.MatchString(v.Actor) || !vaultDigest.MatchString(v.Destination) || !vaultDigest.MatchString(v.Command) || !vaultDigest.MatchString(v.Operation) || (v.Method != "environment" && v.Method != "placeholder") || v.Started <= 0 || v.Started > float64(now.Unix()+60) {
		return false
	}
	if v.Outcome != "running" && v.Outcome != "completed" && v.Outcome != "failed" && v.Outcome != "cancelled" {
		return false
	}
	seen := map[string]bool{}
	for _, id := range v.IDs {
		if !vaultDigest.MatchString(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
func (s *Server) nodeVaultUseHTTP(w http.ResponseWriter, r *http.Request) {
	setSecretIngressHeaders(w)
	if r.Method != http.MethodPost || s.effectiveAuthMode() != "writer" || s.taskDatabasePath() == "" {
		writeJSON(w, 403, map[string]any{"detail": "unavailable"})
		return
	}
	member := s.nodeMemberAuth(r)
	if member == nil || member.State != nodeStateReady || !member.LeaseExpires.After(s.now()) || !containsString(member.Capabilities, "executor") {
		writeJSON(w, 403, map[string]any{"detail": "denied"})
		return
	}
	var v vaultUseRecord
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768))
	d.DisallowUnknownFields()
	if d.Decode(&v) != nil || d.Decode(&struct{}{}) != io.EOF || !v.Remote || !validVaultUse(v, s.now()) {
		writeJSON(w, 400, map[string]any{"detail": "invalid event"})
		return
	}
	if v.Destination != sha256Hex([]byte(member.Name)) || v.Command != sha256Hex([]byte("shell_exec")) || v.Method != "environment" {
		writeJSON(w, 403, map[string]any{"detail": "denied"})
		return
	}
	s.mu.Lock()
	retention := s.hubSettingIntLocked("completed_job_retention_hours")
	s.mu.Unlock()
	if err := s.putIndependentVaultUse(member.NodeID, v, retention); err != nil {
		writeJSON(w, 503, map[string]any{"detail": "event unavailable"})
		return
	}
	writeJSON(w, 200, map[string]any{"accepted": true, "storage": "independent-v1"})
}

// After restart only the independent audit event remains. Match the authenticated
// executor and hashed operation; never reconstruct a task or persist its output.
func (s *Server) finishPendingVaultAudit(w http.ResponseWriter, r *http.Request, name, id string, raw []byte) bool {
	if !strings.HasSuffix(id, historySuffix(name)) {
		return false
	}
	var result struct {
		Result any
		Error  any
	}
	if json.Unmarshal(raw, &result) != nil || result.Result == nil && result.Error == nil {
		return false
	}
	var event vaultUseRecord
	digest := sha256Hex([]byte(id))
	var payload []byte
	err := s.withTaskReadDatabase(func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT payload FROM vault_outbox WHERE event_id=?`, sha256Hex([]byte(digest))).Scan(&payload)
	})
	if err != nil || json.Unmarshal(payload, &event) != nil || !event.Remote || event.Operation != digest || event.Destination != sha256Hex([]byte("shell:"+name)) {
		return false
	}
	if event.Outcome == "running" {
		status := "completed"
		if result.Error != nil {
			status = "failed"
		}
		err = s.withTaskDatabase(func(tx *taskTransaction) error {
			return tx.enqueueVaultUse(persistedShellTask{ID: id, StartedAt: event.Started, VaultUse: &event, Status: status, Result: result.Result})
		})
		if err != nil {
			writeJSON(w, 503, map[string]any{"detail": "audit unavailable"})
			return true
		}
		s.mu.Lock()
		s.forwardVaultUseLocked(r, &shellJob{ID: id, StartedAt: event.Started, VaultUse: &event, Status: status, Result: result.Result})
		s.mu.Unlock()
	}
	writeJSON(w, 200, map[string]any{"ok": true, "id": id, "owner_id": s.localReadbackOwnerID()})
	return true
}

func (s *Server) forwardVaultUseLocked(r *http.Request, j *shellJob) {
	if j == nil || j.VaultUse == nil || s.nodeIdentity == nil || s.effectiveAuthMode() != "reader" {
		return
	}
	record := *j.VaultUse
	record.Operation = sha256Hex([]byte(j.ID))
	record.Started = j.StartedAt
	record.Outcome = vaultOutcome(j.Status, j.Result)
	origin := strings.TrimRight(s.nodeIdentity.WriterURL, "/")
	token := s.nodeIdentity.NodeKey
	body, err := json.Marshal(record)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, origin+nodeVaultUsePath, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	s.mu.Unlock()
	resp, err := s.nodeBearerAdmissionClient.Do(req)
	if err == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		resp.Body.Close()
	}
	s.mu.Lock()
}
func (s *Server) remoteVaultHistory(id string) ([]vaultUsage, string, string, error) {
	out := []vaultUsage{}
	last, first := "", ""
	s.mu.Lock()
	limit := s.hubSettingIntLocked("audit_max_events")
	s.mu.Unlock()
	err := s.withTaskDatabase(func(tx *taskTransaction) error {
		if _, err := tx.tx.Exec("CREATE TABLE IF NOT EXISTS vault_uses (event_id TEXT PRIMARY KEY, started REAL NOT NULL, payload BLOB NOT NULL)"); err != nil {
			return err
		}
		if _, err := tx.tx.Exec("CREATE TABLE IF NOT EXISTS vault_last_use (vault_id TEXT PRIMARY KEY, tracking_since REAL NOT NULL, last_use REAL NOT NULL)"); err != nil {
			return err
		}
		var firstTime, lastTime float64
		if err := tx.tx.QueryRow("SELECT tracking_since,last_use FROM vault_last_use WHERE vault_id=?", id).Scan(&firstTime, &lastTime); err == nil {
			first = time.Unix(0, int64(firstTime*1e9)).UTC().Format(time.RFC3339)
			last = time.Unix(0, int64(lastTime*1e9)).UTC().Format(time.RFC3339)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		rows, err := tx.tx.Query("SELECT payload FROM vault_uses WHERE EXISTS (SELECT 1 FROM json_each(vault_uses.payload,'$.ids') WHERE value=?) ORDER BY started DESC LIMIT ?", id, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var data []byte
			if err := rows.Scan(&data); err != nil {
				return err
			}
			var record vaultUseRecord
			if json.Unmarshal(data, &record) != nil || !validVaultUse(record, s.now()) {
				return errors.New("invalid stored event")
			}
			out = append(out, vaultUsage{Time: time.Unix(0, int64(record.Started*1e9)).UTC().Format(time.RFC3339), Actor: record.Actor[:16], Destination: record.Destination[:16], Command: record.Command[:16], Method: record.Method, Outcome: record.Outcome})
		}
		return rows.Err()
	})
	return out, first, last, err
}
