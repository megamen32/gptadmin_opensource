package hub_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
)

func TestDurableProbeEnrolsOnlyPendingExecutor(t *testing.T) {
	s := hub.New(hub.Config{CtlToken: "fixture-admin", ShellToken: "fixture-shared-shell-token", ConfigDir: t.TempDir()})
	h := s.Handler()
	request := func(path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const token = "fixture-independent-executor-token"
	if weak := request("/queue/weak/durable-capability", "short"); weak.Code != http.StatusUnauthorized {
		t.Fatalf("weak credential: %d %s", weak.Code, weak.Body.String())
	}
	probe := request("/queue/new-worker/durable-capability?server_id=fixture&fingerprint=fixture&public_key=fixture", token)
	if probe.Code != http.StatusOK || !strings.Contains(probe.Body.String(), `"durable_accept":1`) {
		t.Fatalf("durable probe: %d %s", probe.Code, probe.Body.String())
	}
	servers := request("/servers", "fixture-admin")
	if servers.Code != http.StatusOK || !strings.Contains(servers.Body.String(), `"awaiting_approval"`) || !strings.Contains(servers.Body.String(), "new-worker") {
		t.Fatalf("executor not pending: %d %s", servers.Code, servers.Body.String())
	}
	denied := request("/queue/new-worker?timeout=0&durable_accept=1", "fixture-foreign-executor-token")
	if denied.Code != http.StatusUnauthorized {
		t.Fatalf("foreign token: %d %s", denied.Code, denied.Body.String())
	}
	denied = request("/queue/new-worker/durable-capability", "fixture-foreign-executor-token")
	if denied.Code != http.StatusUnauthorized {
		t.Fatalf("foreign capability probe: %d %s", denied.Code, denied.Body.String())
	}
	pending := request("/queue/new-worker?timeout=0&durable_accept=1", token)
	if pending.Code != http.StatusOK || !strings.Contains(pending.Body.String(), "awaiting_approval") {
		t.Fatalf("pending queue: %d %s", pending.Code, pending.Body.String())
	}
}
