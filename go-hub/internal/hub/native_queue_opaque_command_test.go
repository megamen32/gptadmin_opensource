package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestNativeQueueOpaqueCommandWireAndLegacyShape(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	owner, err := s.ensureTaskOwnerLocked()
	if err != nil {
		t.Fatal(err)
	}
	job := &shellJob{OwnerID: owner, CreatedAt: nowFloat(), ID: "transport-test-receipt", Server: "fixture", ToolName: "shell_exec", Status: "queued", RequestKey: "inert-operation", Cmd: "printf harmless"}
	durable := httptest.NewRequest(http.MethodGet, "/queue/fixture?durable_accept=1&protected_output=1", nil)
	capable := httptest.NewRequest(http.MethodGet, "/queue/fixture?durable_accept=1&protected_output=1&original_command_v1=1", nil)
	legacy, err := s.encodeShellQueueJobLocked(job, durable)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := s.encodeShellQueueJobLocked(job, capable)
	if err != nil || !bytes.Equal(legacy, raw) {
		t.Fatalf("legacy payload changed: %v", err)
	}
	job.originalCommand = []byte{0, 255, '{', ' ', '}', '\n'}
	want := bytes.Clone(job.originalCommand)
	if _, err := s.reserveDurableTaskRequest(job.RequestKey, "fixture-command-fingerprint"); err != nil {
		t.Fatal(err)
	}
	s.shellJobs[job.ID] = job
	if err := s.saveTaskStateLocked(job.ID); err != nil {
		t.Fatal(err)
	}
	if wire, err := s.encodeShellQueueJobLocked(job, durable); err == nil || len(wire) != 0 {
		t.Fatal("opaque original command must not be delivered to an undeclared capability")
	}
	wire, err := s.encodeShellQueueJobLocked(job, capable)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct{ OriginalCommand []byte }
	var value map[string]json.RawMessage
	if json.Unmarshal(wire, &value) != nil || json.Unmarshal(value["original_command"], &decoded.OriginalCommand) != nil ||
		!bytes.Equal(decoded.OriginalCommand, want) {
		t.Fatal("private queue wire lost original bytes")
	}
	for _, key := range []string{"cmd", "arguments", "env", "cwd"} {
		if _, ok := value[key]; ok {
			t.Fatal("opaque wire left an executable legacy input")
		}
	}
	if shellQueuePayload(job, nil)["original_command"] != nil {
		t.Fatal("ordinary projection exposed opaque original command")
	}
	job.originalCommand = []byte("different")
	if err := s.saveTaskStateLocked(job.ID); err == nil {
		t.Fatal("changed original bytes accepted by the Hub for the same Job")
	}
	job.originalCommand = bytes.Clone(want)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := os.ReadFile(s.taskDatabasePath())
	if err != nil || bytes.Contains(db, []byte(base64.StdEncoding.EncodeToString(want))) {
		t.Fatal("Hub storage retained literal original bytes or was unavailable")
	}
	reopened := New(Config{ConfigDir: s.cfg.ConfigDir})
	defer reopened.Close()
	if err := reopened.recoverQuorumPendingShellLocked(context.Background(), job.Server); err != nil {
		t.Fatal(err)
	}
	got := reopened.shellJobs[job.ID]
	if got == nil || !bytes.Equal(got.originalCommand, want) || len(reopened.shellQueues[job.Server]) != 1 {
		t.Fatal("sealed Hub pending state lost original bytes across restart")
	}
	after, err := reopened.encodeShellQueueJobLocked(got, capable)
	if err != nil || !bytes.Equal(after, wire) {
		t.Fatal("recovered private queue representation changed")
	}
}
