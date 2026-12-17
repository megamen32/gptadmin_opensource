package hub

import (
	"net/http"
	"strings"
	"testing"
)

func TestTasksListShowsOnlyOwnedReceiptsWithoutReplay(t *testing.T) {
	s, r := taskBridgeFixture(t)
	id := startBridgeTask(t, s, r)
	foreign := requestWithAuthClaims(r, map[string]any{"sub": "foreign", "client_id": "foreign", "jti": "foreign-key", "scope": "gptadmin.read gptadmin.exec", "access_mode": accessModeFull})

	own, st := codeModeRun(t, s, r, map[string]any{"code": "return mcp.tasks.list({limit:5});"})
	if st != http.StatusOK {
		t.Fatalf("owned task list failed: %d %#v", st, own)
	}
	rows := outputRows(mapValue(own["result"])["tasks"])
	if len(rows) != 1 || firstString(mapValue(rows[0]), "task_id") != id || firstString(mapValue(rows[0]), "get") == "" {
		t.Fatalf("active task disappeared from list: %#v", own)
	}
	if mapValue(own["result"])["replay"] != false {
		t.Fatalf("task list should never replay operations: %#v", own)
	}
	other, status := codeModeRun(t, s, foreign, map[string]any{"code": "return mcp.tasks.list({limit:5});"})
	if status == http.StatusOK && len(outputRows(mapValue(other["result"])["tasks"])) > 0 {
		t.Fatalf("foreign caller viewed another principal's tasks: %#v", other)
	}
	s.mu.Lock()
	count := len(s.shellJobs)
	s.mu.Unlock()
	if count != 1 {
		t.Fatalf("task list created an operation: %d", count)
	}
}

func TestTasksListSurvivesNewHubProcessWithSameCaller(t *testing.T) {
	root := t.TempDir()
	a := startOpHub(t, root)
	route := observeOpQueue(t, a)
	startOpExecutor(t, route, t.TempDir())
	start := func(h opHub, key string) string {
		task := opStart(t, h, "printf operation-done", key)
		opReceipt(t, h, task)
		return firstString(task, "taskId")
	}
	old := start(a, "old")
	latest := start(a, "latest")
	a.stop()
	b := startOpHub(t, root)
	route.retarget(t, b.addr)
	if foreign := opList(t, b, ""); len(outputRows(foreign["tasks"])) != 0 || foreign["complete"] != true {
		t.Fatalf("foreign history: %v", foreign)
	}
	b.token = a.token
	page := opList(t, b, "")
	rows := outputRows(page["tasks"])
	cursor := firstString(page, "next_cursor")
	if len(rows) != 1 || firstString(mapValue(rows[0]), "task_id") != latest || cursor == "" {
		t.Fatalf("restart lost receipt: %v", page)
	}
	start(b, "insert")
	page = opList(t, b, cursor)
	rows = outputRows(page["tasks"])
	if len(rows) != 1 || firstString(mapValue(rows[0]), "task_id") != old || page["complete"] != true {
		t.Fatalf("unstable next page: %v", page)
	}
}

func TestTaskListPaginationDoesNotSkipUnreturnedItems(t *testing.T) {
	s, r := taskBridgeFixture(t)
	expected := map[string]bool{}
	for i := 0; i < 4; i++ {
		expected[startBridgeTask(t, s, r)] = true
	}
	cursor := ""
	seen := map[string]bool{}
	for i := 0; i < 6; i++ {
		page, err := s.listOwnedTasksForRequest(r, 1, cursor)
		if err != nil {
			t.Fatal(err)
		}
		rows := outputRows(page["tasks"])
		for _, item := range rows {
			id := firstString(mapValue(item), "task_id")
			if !expected[id] || seen[id] {
				t.Fatalf("missing or duplicate task: %s %#v", id, page)
			}
			seen[id] = true
		}
		cursor = firstString(page, "next_cursor")
		if cursor == "" {
			break
		}
	}
	if len(seen) != len(expected) {
		t.Fatalf("pagination skipped tasks: got %d want %d", len(seen), len(expected))
	}
}

func TestTasksListRejectsBadCursorAndDoesNotLeakOtherOwners(t *testing.T) {
	s, r := taskBridgeFixture(t)
	_ = startBridgeTask(t, s, r)
	for _, cursor := range []string{"-1", "not-a-cursor", "1000001"} {
		if _, err := s.listOwnedTasksForRequest(r, 5, cursor); err == nil {
			t.Errorf("invalid cursor %q accepted", cursor)
		}
	}
	unknown := requestWithAuthClaims(r, map[string]any{"client_id": "other", "sub": "other", "jti": "other-key", "scope": "gptadmin.read gptadmin.exec", "access_mode": accessModeFull})
	out, err := s.listOwnedTasksForRequest(unknown, 5, "")
	if err != nil || len(outputRows(out["tasks"])) != 0 {
		t.Fatalf("foreign task listing leaked data: %v %#v", err, out)
	}
	if strings.Contains(adminPreview(out), "task-fixture") {
		t.Fatal("request input leaked through list")
	}
}
