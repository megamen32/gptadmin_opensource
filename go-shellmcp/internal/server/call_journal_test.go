package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func TestJournalArgumentsHoldNoFilledInSecret(t *testing.T) {
	marks := &hub.CallJournal{Secrets: map[string]string{"TOKEN": "<secret:key>", "GPTADMIN_MARK_1": "<secret:site>"}}
	env := map[string]string{"TOKEN": "v4lue", "GPTADMIN_MARK_1": "v4lue-two", "LANG": "C"}
	for name, c := range map[string]struct {
		job  hub.QueueJob
		tool string
		argv []string
		want string
	}{
		"marks": {hub.QueueJob{Cmd: "login ${GPTADMIN_MARK_1}", Env: env, Journal: marks}, "shell_exec", nil, `{"cmd":"login <secret:site>","env":{"LANG":"C","TOKEN":"<secret:key>"}}`},
		// The previous Hub does not say which values are secret.
		"previous hub, shell":      {hub.QueueJob{Cmd: "login", Env: env}, "shell_exec", nil, `{"cmd":"login","env":{"GPTADMIN_MARK_1":"(not recorded)","LANG":"(not recorded)","TOKEN":"(not recorded)"}}`},
		"previous hub, other tool": {hub.QueueJob{Arguments: map[string]any{"password": "v4lue", "a": 1}}, "mcp_call", nil, `{"argument_names":["a","password"]}`},
		"other tool":               {hub.QueueJob{Arguments: map[string]any{"path": "/etc/hosts", "_connection_id": "c"}, Journal: &hub.CallJournal{}}, "read_file", nil, `{"path":"/etc/hosts"}`},
		"hub gave the text":        {hub.QueueJob{Journal: &hub.CallJournal{Arguments: map[string]any{"argv": []any{"x", "<secret:key>"}}}}, "shell_exec", []string{"x", "v4lue"}, `{"argv":["x","<secret:key>"]}`},
		"signed argv":              {hub.QueueJob{Journal: &hub.CallJournal{}}, "shell_exec", []string{"ls", "-l"}, `{"argv":["ls","-l"]}`},
	} {
		raw, err := json.Marshal(journalArguments(c.job, c.tool, c.argv))
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		_ = json.Unmarshal(raw, &got)
		_ = json.Unmarshal([]byte(c.want), &want)
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(want)
		if string(a) != string(b) {
			t.Errorf("%s:\n got %s\nwant %s", name, a, b)
		}
	}
}

func TestAnswerTermFallsWithSize(t *testing.T) {
	full := 72 * time.Hour
	for size, want := range map[int64]time.Duration{0: full, 64 << 10: full, 1 << 20: 18 * time.Hour, 1 << 40: time.Hour} {
		if got := answerTerm(full, size); got != want {
			t.Errorf("%d bytes: %s, want %s", size, got, want)
		}
	}
	if got := answerTerm(time.Second, 1<<40); got != time.Second {
		t.Errorf("longer than the owner's term: %s", got)
	}
}

func TestJournalSettingsOfTheMachineWin(t *testing.T) {
	get := func(values map[string]string) func(string) string { return func(k string) string { return values[k] } }
	own := callJournalFromEnv(get(map[string]string{"SHELLMCP_CALL_JOURNAL": "off", "SHELLMCP_CALL_JOURNAL_DIR": "/mnt/hdd/calls", "SHELLMCP_CALL_JOURNAL_MAX_MB": "20480"})).WithDefaultDir("/id")
	if own.Dir != "/mnt/hdd/calls" || own.Enabled == nil || *own.Enabled || own.MaxBytes == nil || *own.MaxBytes != 20<<30 {
		t.Errorf("own settings: %+v", own)
	}
	if def := callJournalFromEnv(get(map[string]string{"SHELLMCP_CALL_JOURNAL_MAX_MB": "-5"})).WithDefaultDir("/id"); def.Dir != "/id/calls" || def.Enabled != nil || def.MaxBytes != nil {
		t.Errorf("defaults: %+v", def)
	}
	s := New(Config{IdentityDir: t.TempDir(), DisableSelfUpdate: true, CallJournal: own.WithDefaultDir("")})
	defer s.Close()
	s.applyHubRuntimeSettings(map[string]any{"call_journal_enabled": true, "call_journal_max_mb": 5})
	if s.calls.Enabled() || s.calls.Limit() != 20<<30 {
		t.Errorf("the Hub overrode the machine: %v %d", s.calls.Enabled(), s.calls.Limit())
	}
}

// The first walk after a start may come before the owner's longer term does.
func TestAnswerWaitsForTheHubTerm(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir + "/identity", OutboxDir: dir + "/outbox", HubURL: "http://127.0.0.1:1", SpoolRetention: 72 * time.Hour, DisableSelfUpdate: true})
	defer s.Close()
	row := hub.HistoryRow{ID: "t1_large", Scope: "a", Created: 1}
	if err := s.saveHistory(row, hub.TaskResult{ID: row.ID, Result: map[string]any{"returncode": 0, "stdout": strings.Repeat("x", 1<<20)}}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-24 * time.Hour)
	path := filepath.Join(s.historyDir(), row.ID+".result")
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	state := func(settings map[string]any) string {
		t.Helper()
		if settings != nil {
			s.applyHubRuntimeSettings(settings)
		}
		if err := s.pruneHistory(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		return s.answerState(row.ID)
	}
	if got := state(nil); got != "kept" {
		t.Fatalf("before the Hub's settings: %s", got)
	}
	if got := state(map[string]any{"storage_max_mb": 500, "spool_retention_hours": 720}); got != "kept" {
		t.Fatalf("within the owner's term: %s", got)
	}
	if got := state(map[string]any{"spool_retention_hours": 72}); got != "deleted" {
		t.Fatalf("after the term: %s", got)
	}
}
