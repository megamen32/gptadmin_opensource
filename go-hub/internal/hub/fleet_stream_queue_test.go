package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// queueOnlyHub registers an approved executor that polls the command queue. It
// repeats the stream capability of its own node, but no route reaches it.
func queueOnlyHub(t *testing.T) (*Server, *http.Request) {
	t.Helper()
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "queue-only-token", PublicOrigin: "https://hub.test"})
	t.Cleanup(func() { s.Close() })
	s.mu.Lock()
	s.agents["shell:laptop"] = &Agent{AgentID: "shell:laptop", Name: "laptop", Kind: "virtual_shell", Status: "online",
		Meta: map[string]any{"approved": true, "file_transfer_version": 4, "file_stream_version": 1}}
	s.mu.Unlock()
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer queue-only-token")
	return s, r
}

func TestQueueOnlyExecutorCopiesThroughHubRelay(t *testing.T) {
	s, r := queueOnlyHub(t)
	version, err := s.fleetStreamVersion(r, "file:laptop")
	if err != nil || version != 0 {
		t.Fatalf("queue-only executor was chosen for a direct stream: version=%d err=%v", version, err)
	}
}

func TestQueueOnlyExecutorFileShareExplainsTheWayOut(t *testing.T) {
	s, r := queueOnlyHub(t)
	receipt, status := s.forwardFilePeerCall(r, "shell:laptop", fileShareToolName, map[string]any{"action": "download_url"})
	message := firstString(receipt, "error")
	if status != http.StatusServiceUnavailable || !strings.Contains(message, "file:laptop") || !strings.Contains(message, "fleet_transfer") {
		t.Fatalf("status=%d error=%q", status, message)
	}
}
