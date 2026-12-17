package hub

import (
	"errors"
	"testing"
)

// ADR 0005: exercise the legacy transaction and its failure triggers directly.
func insertLegacyRequestTask(s *Server, key string) (map[string]any, int) {
	id := newID()
	err := s.withTaskDatabase(func(tx *taskTransaction) error {
		return tx.save(persistedTaskState{SavedAt: nowFloat(), Shell: map[string]persistedShellTask{id: {ID: id, Server: "host", ToolName: "shell_exec", Status: "queued", CreatedAt: nowFloat(), RequestKey: key}}})
	})
	if err != nil {
		return taskPersistenceFailure(err), 503
	}
	return map[string]any{"job_id": id, "status": "queued"}, 200
}

func TestArchitectureSameKeyRetriesKnownUncommittedFailure(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	if err := s.withTaskDatabase(func(tx *taskTransaction) error {
		_, err := tx.tx.Exec(`CREATE TRIGGER reject_enqueue BEFORE INSERT ON task_records WHEN NEW.kind IN ('shell','relay') BEGIN SELECT RAISE(ABORT,'temporary enqueue failure'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const key = "retry-after-write-failure"
	submit := func() (map[string]any, int) {
		return s.executeDurableTaskRequest(key, "fp", func() (map[string]any, int) { return insertLegacyRequestTask(s, key) })
	}
	failed, code := submit()
	state, err := s.readTaskState()
	if code != 503 || err != nil || len(state.Shell) != 0 || len(s.shellQueues["host"]) != 0 {
		t.Fatalf("unexpected failed enqueue: %d %v", code, failed)
	}
	if err := s.withTaskDatabase(func(tx *taskTransaction) error { _, err := tx.tx.Exec(`DROP TRIGGER reject_enqueue`); return err }); err != nil {
		t.Fatal(err)
	}
	retried, code := submit()
	state, err = s.readTaskState()
	if code != 200 || firstString(retried, "job_id") == "" || err != nil || len(state.Shell) != 1 || state.Shell[firstString(retried, "job_id")].Status != "queued" {
		t.Fatalf("known uncommitted failure stuck in replay cache: %d %v", code, retried)
	}
}

func TestArchitectureTransientResponseFailureReplaysAssociatedTask(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	id := ""
	response, code := s.executeDurableTaskRequest("associated-key", "fp", func() (map[string]any, int) {
		created, _ := insertLegacyRequestTask(s, "associated-key")
		id = firstString(created, "job_id")
		return taskPersistenceFailure(errors.New("temporary result-read failure")), 503
	})
	if id == "" || code != 503 {
		t.Fatalf("fixture failure: %d %v", code, response)
	}
	called := false
	replay, code := s.executeDurableTaskRequest("associated-key", "fp", func() (map[string]any, int) { called = true; return nil, 200 })
	if called || code != 200 || firstString(replay, "job_id") != id {
		t.Fatalf("associated task hidden by cached temporary error: %d %v executed=%v", code, replay, called)
	}
}
