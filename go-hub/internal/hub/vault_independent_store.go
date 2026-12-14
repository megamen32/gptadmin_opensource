package hub

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
)

// Only fixed, opaque identifiers and enum outcomes enter this local store.
func (s *Server) putIndependentVaultUse(node string, v vaultUseRecord, retention int) error {
	if s.cfg.ConfigDir == "" {
		return errors.New("independent audit storage unavailable")
	}
	path := filepath.Join(s.cfg.ConfigDir, "independent-vault-audit.sqlite")
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("invalid audit storage")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	db, err := openTaskDatabase(path)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS audit_events (event_id TEXT PRIMARY KEY, vault_id TEXT NOT NULL, started REAL NOT NULL, actor TEXT NOT NULL, destination TEXT NOT NULL, command TEXT NOT NULL, method TEXT NOT NULL, outcome TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS audit_events_by_vault ON audit_events(vault_id,started DESC)`,
		`CREATE TABLE IF NOT EXISTS audit_last_use (vault_id TEXT PRIMARY KEY, tracking_since REAL NOT NULL, last_use REAL NOT NULL)`,
	} {
		if _, err = tx.Exec(ddl); err != nil {
			return err
		}
	}
	for _, id := range v.IDs {
		eventID := sha256Hex([]byte(node + ":" + v.Operation + ":" + id))
		var vault, actor, destination, command, method, outcome string
		var started float64
		err = tx.QueryRow(`SELECT vault_id,started,actor,destination,command,method,outcome FROM audit_events WHERE event_id=?`, eventID).Scan(&vault, &started, &actor, &destination, &command, &method, &outcome)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.Exec(`INSERT INTO audit_events VALUES(?,?,?,?,?,?,?,?)`, eventID, id, v.Started, v.Actor, v.Destination, v.Command, v.Method, v.Outcome)
		case err != nil:
			return err
		default:
			if vault != id || started != v.Started || actor != v.Actor || destination != v.Destination || command != v.Command || method != v.Method {
				return errors.New("conflicting audit event")
			}
			if outcome != v.Outcome {
				if outcome == "running" {
					_, err = tx.Exec(`UPDATE audit_events SET outcome=? WHERE event_id=?`, v.Outcome, eventID)
				} else if v.Outcome != "running" {
					return errors.New("conflicting audit outcome")
				}
			}
		}
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO audit_last_use VALUES(?,?,?) ON CONFLICT(vault_id) DO UPDATE SET tracking_since=MIN(tracking_since,excluded.tracking_since),last_use=MAX(last_use,excluded.last_use)`, id, v.Started, v.Started); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`DELETE FROM audit_events WHERE event_id IN (SELECT event_id FROM audit_events WHERE started<? AND outcome!='running' ORDER BY started LIMIT 128)`, float64(s.now().Unix()-int64(retention)*3600))
	if err != nil {
		return err
	}
	return tx.Commit()
}
