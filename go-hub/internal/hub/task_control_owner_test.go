package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A hub that does not hold the record must not report success, and must not
// invent an owner for a task nobody can see.
func TestTaskControlAtOwnerFailsClosedWithoutOwner(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), DefaultTimeout: 2 * time.Second})
	defer s.Close()
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	for _, tc := range []struct{ name, id, hint string }{
		{"unknown task", "t1_missing", ""},
		{"scoped id of another hub", "ot1.YWJj.t1_1_x", ""},
	} {
		result, rpcErr := s.taskControlAtOwner(request, tc.id, ownerHint{OwnerID: tc.hint})
		if result != nil || rpcErr == nil {
			t.Fatalf("%s: control without an owner returned result=%#v err=%#v", tc.name, result, rpcErr)
		}
	}
}
