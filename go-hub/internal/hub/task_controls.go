package hub

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// Cancellation shares the task transaction and survives a lost poll response.
// The original task's final result is its acknowledgement; until then any Hub
// may redeliver the control after 30 seconds. The worker action is idempotent.
func (s *Server) nextDurableTaskControlLocked(server string) (string, error) {
	if s.cfg.ConfigDir == "" {
		return "", nil
	}
	var id string
	err := s.withTaskDatabase(func(t *taskTransaction) error {
		err := t.tx.QueryRow(`SELECT task_id FROM task_controls WHERE server=? AND next_attempt<=? ORDER BY next_attempt,task_id LIMIT 1`, server, nowFloat()).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = t.tx.Exec(`UPDATE task_controls SET next_attempt=? WHERE task_id=?`, nowFloat()+30, id)
		if err != nil {
			return err
		}
		return t.captureTaskControl(id)
	})
	if err != nil {
		return "", err
	}
	if id != "" {
		s.removeLocalTaskControlLocked(server, id)
	}
	return id, nil
}
func (s *Server) removeLocalTaskControlLocked(server, id string) {
	queue := s.shellControls[server]
	out := queue[:0]
	for _, item := range queue {
		if item.TaskID != id {
			out = append(out, item)
		}
	}
	s.shellControls[server] = out
}
func (s *Server) acknowledgeTaskControlLocked(server, id string) error {
	observed := nowFloat()
	var acknowledged *persistedShellTask
	var revision int64
	if err := s.withTaskDatabase(func(t *taskTransaction) error {
		t.vaultOutboxMax = s.hubSettingIntLocked("vault_outbox_max_events")
		var exists bool
		if err := t.tx.QueryRow("SELECT EXISTS(SELECT 1 FROM task_controls WHERE task_id=? AND server=?)", id, server).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return nil
		} // Duplicate acknowledgements retain the first completion time.
		var payload []byte
		var persisted persistedShellTask
		err := t.tx.QueryRow("SELECT payload,revision FROM task_records WHERE kind='shell' AND key=?", id).Scan(&payload, &persisted.Revision)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if err := json.Unmarshal(payload, &persisted); err != nil {
				return err
			}
			previous := persisted.DoneAt
			if persisted.Server == server {
				persisted.DoneAt = cancellationAcknowledgedAt(persisted.Status, persisted.StartedAt, previous, observed)
			}
			if persisted.DoneAt != previous {
				if err := t.save(persistedTaskState{Shell: map[string]persistedShellTask{id: persisted}}); err != nil {
					return err
				}
				acknowledged, revision = &persisted, t.revisions["shell:"+id]
			}
		}
		result, err := t.tx.Exec("DELETE FROM task_controls WHERE task_id=? AND server=?", id, server)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err != nil {
			return err
		} else if affected == 1 {
			return t.captureQuorumRow("task_controls", id, nil, true)
		}
		return nil
	}); err != nil {
		return err
	}
	if acknowledged != nil {
		if job := s.shellJobs[id]; job != nil && job.Server == server && job.Status == "cancelled" {
			job.DoneAt, job.Revision = acknowledged.DoneAt, revision
		}
	}
	if job := s.shellJobs[id]; job != nil && job.Server == server {
		job.CancelPending = false
	}
	s.removeLocalTaskControlLocked(server, id)
	return nil
}
