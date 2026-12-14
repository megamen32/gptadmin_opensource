package hub

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// This store is deliberately independent of task and quorum snapshots.
func (s *Server) independentVaultHistory(id string) ([]vaultUsage, error) {
	out := []vaultUsage{}
	if s.cfg.ConfigDir == "" {
		return out, nil
	}
	path := filepath.Join(s.cfg.ConfigDir, "independent-vault-audit.sqlite")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("invalid independent audit store")
	}
	s.mu.Lock()
	limit := s.hubSettingIntLocked("audit_max_events")
	s.mu.Unlock()
	err = withTaskSnapshotRead(path, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT event_id,started,actor,destination,command,method,outcome FROM audit_events WHERE vault_id=? ORDER BY started DESC LIMIT ?", id, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var event, actor, destination, command, method, outcome string
			var started float64
			if err := rows.Scan(&event, &started, &actor, &destination, &command, &method, &outcome); err != nil {
				return err
			}
			if !vaultDigest.MatchString(event) || !vaultDigest.MatchString(actor) || !vaultDigest.MatchString(destination) || !vaultDigest.MatchString(command) || started <= 0 || (method != "environment" && method != "placeholder") || (outcome != "running" && outcome != "completed" && outcome != "failed" && outcome != "cancelled" && outcome != "unresolved") {
				return errors.New("invalid independent audit event")
			}
			out = append(out, vaultUsage{Time: time.Unix(0, int64(started*1e9)).UTC().Format(time.RFC3339), Actor: actor[:16], Destination: destination[:16], Command: command[:16], Method: method, Outcome: outcome})
		}
		return rows.Err()
	})
	return out, err
}

func (s *Server) independentVaultLastUse(id string) (string, string, error) {
	path := filepath.Join(s.cfg.ConfigDir, "independent-vault-audit.sqlite")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) || s.cfg.ConfigDir == "" {
		return "", "", nil
	} else if err != nil {
		return "", "", err
	}
	var since, last float64
	err := withTaskSnapshotRead(path, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='audit_last_use'").Scan(&exists); err != nil || exists == 0 {
			return err
		}
		err := tx.QueryRow("SELECT tracking_since,last_use FROM audit_last_use WHERE vault_id=?", id).Scan(&since, &last)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	format := func(v float64) string {
		if v <= 0 {
			return ""
		}
		return time.Unix(0, int64(v*1e9)).UTC().Format(time.RFC3339)
	}
	return format(since), format(last), err
}
