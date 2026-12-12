package hub

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAdminTaskOutputReadBoundary(t *testing.T) {
	s := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer s.Close()
	seedCompactTasks(t, s,
		&shellJob{ID: "plain-output", Server: "fixture", ToolName: "shell_exec", Status: "completed", CreatedAt: nowFloat() - 4, DoneAt: nowFloat() - 2, Result: map[string]any{"stdout": "inline"}},
		&shellJob{ID: "old-machine-output", Server: "fixture", MachineID: "old-recorded-machine", ToolName: "shell_exec", Status: "completed", CreatedAt: nowFloat() - 4, DoneAt: nowFloat() - 2, Result: map[string]any{"_spilled": true, "stdout_path": "/spool/original.stdout"}},
	)
	before := len(s.shellJobs)
	for _, tc := range []struct {
		name, id, method, body string
		want                   int
	}{
		{"method", "plain-output", "GET", "", 405},
		{"unknown", "missing", "POST", `{"stream":"stdout","action":"download_begin"}`, 404},
		{"no spill", "plain-output", "POST", `{"stream":"stdout","action":"download_begin"}`, 404},
		{"cannot supply a path", "plain-output", "POST", `{"stream":"stdout","action":"download_begin","path":"/private/other"}`, 400},
		{"invalid stream", "plain-output", "POST", `{"stream":"secret","action":"download_begin"}`, 400},
		{"no upload", "plain-output", "POST", `{"stream":"stdout","action":"upload_begin"}`, 400},
		{"negative offset", "plain-output", "POST", `{"stream":"stdout","action":"download_chunk","transfer_id":"t","offset":-1}`, 400},
		{"bounded chunk", "plain-output", "POST", `{"stream":"stdout","action":"download_chunk","transfer_id":"t","max_bytes":32769}`, 400},
		{"machine changed", "old-machine-output", "POST", `{"stream":"stdout","action":"download_begin"}`, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, "/admin/api/tasks/"+tc.id+"/output", strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer compact-admin")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("HTTP %d want %d: %s", w.Code, tc.want, w.Body.String())
			}
		})
	}
	if len(s.shellJobs) != before {
		t.Fatal("rejected output request dispatched an executor job")
	}
}

func TestTaskOutputDecisions(t *testing.T) {
	for _, tc := range []struct {
		path string
		ok   bool
	}{
		{"/spool/out", true}, {`C:\spool\out`, true}, {`\\server\share\out`, true},
		{"relative", false}, {"../out", false}, {"/spool/\nwrong", false}, {"", false},
	} {
		got := taskOutputFile(map[string]any{"result": map[string]any{"_spilled": true, "stdout_path": tc.path}}, "stdout")
		if (got != "") != tc.ok {
			t.Fatalf("path %q: %q", tc.path, got)
		}
	}
	if taskOutputFile(map[string]any{"arguments": map[string]any{"_spilled": true, "stdout_path": "/arbitrary"}}, "stdout") != "" {
		t.Fatal("input arguments masqueraded as an output")
	}
	rows := []map[string]any{{"machine_id": "original", "primary_target": "shell:renamed", "primary_available": true, "identity_verified": true}}
	targets := map[string]string{"file:renamed": "original"}
	if taskOutputFileTarget("original", rows, targets) != "file:renamed" {
		t.Fatal("physical rename lost original result route")
	}
	if taskOutputFileTarget("", rows, targets) != "" || taskOutputFileTarget("replacement", rows, targets) != "" {
		t.Fatal("unknown original identity was guessed")
	}
	targets["file:renamed"] = "replacement"
	if taskOutputFileTarget("original", rows, targets) != "" {
		t.Fatal("replacement route accepted")
	}
	for _, tc := range []struct {
		tool, old, current string
		want               bool
	}{
		{"file_transfer", "old", "old", true}, {"file_transfer", "old", "new", false}, {"file_transfer", "old", "", false},
		{"file_transfer", "", "new", true}, {"shell_exec", "old", "new", true},
	} {
		if fileTransferMachineMatches(tc.tool, tc.old, tc.current) != tc.want {
			t.Fatalf("transfer identity decision: %+v", tc)
		}
	}
}

func TestTaskOutputQueueRetainsOriginalPhysicalMachine(t *testing.T) {
	s := New(Config{})
	defer s.Close()
	request := httptest.NewRequest("GET", "/queue/fixture", nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.agents["shell:fixture"] = &Agent{AgentID: "shell:fixture", Status: "online", Meta: map[string]any{"approved": true, "server_id": "old", "fingerprint": "pin"}}
	original := s.taskMachineIdentityLocked("shell:fixture")
	if original == "" {
		t.Fatal("fixture did not have approved identity")
	}
	job := &shellJob{ID: "output-read", Server: "fixture", ToolName: "file_transfer", MachineID: original, Arguments: map[string]any{"action": "download_begin", "path": "/spool/original.stdout"}}
	if _, err := s.encodeShellQueueJobLocked(job, request); err != nil {
		t.Fatal(err)
	}
	s.agents["shell:fixture"].Meta["server_id"] = "replacement"
	if _, err := s.encodeShellQueueJobLocked(job, request); err != errShellQueueMachineChanged {
		t.Fatalf("read was handed to replacement executor: %v", err)
	}
}

func TestTaskOutputAdmissionReportsPhysicalIdentityConflict(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	s.mu.Lock()
	s.agents["shell:fixture"] = &Agent{AgentID: "shell:fixture", Status: "online", Meta: map[string]any{"approved": true, "server_id": "replacement", "fingerprint": "new-pin"}}
	s.mu.Unlock()
	request := httptest.NewRequest("POST", "/admin/api/tasks/original/output", nil)
	request = request.WithContext(context.WithValue(request.Context(), taskOutputMachineKey{}, "original-recorded-identity"))
	result := s.callShellToolWithFilesystemACLForRequest(request, "file:fixture", "file_transfer", map[string]any{"action": "download_begin", "path": "/spool/original.stdout"}, true, time.Second, "", "", nil, nil)
	if taskResponseStatus(result) != 409 || result["executed"] != false {
		t.Fatalf("identity changed before admission must be a nonexecuted HTTP conflict: %+v", result)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.shellJobs) != 0 || len(s.shellQueues["fixture"]) != 0 {
		t.Fatal("identity mismatch created an executor job")
	}
}
