package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
)

// A writer's approval reaches a reader as an offline enrollment record. The
// reader must drop its stale pending status; otherwise every heartbeat sees an
// enrollment diff it is not allowed to order and cannot save the registry.
func TestReplicatedApprovalReplacesPendingStatusOnReader(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{ConfigDir: dir, ShellToken: strings.Repeat("s", 32), DefaultTimeout: time.Second, PollMaxTimeout: time.Second}
	s := New(cfg)
	defer s.Close()
	const aid = "shell:phone"
	const token = "agent-local-token-0123456789abcdef"
	pending := Agent{AgentID: aid, Name: "Shell: phone", Kind: "virtual_shell", Transport: "long_poll", Status: "awaiting_approval", LastSeen: 100,
		Meta: map[string]any{"self_enrolled": true, "approved": false, "server_id": "dev-1", "fingerprint": "fp-1", "public_key": "pk-1", shellTokenHashMetaKey: shellTokenHash(token)}}
	local := persistentRegistryState{Agents: map[string]Agent{aid: pending}}
	if err := writeAccessStateJSON(s.registryStatePath(), local, 16<<20); err != nil {
		t.Fatal(err)
	}
	cp := pending
	s.agents[aid] = &cp
	s.localExecutorTokens = map[string]string{aid: token}

	approved := pending
	approved.Status = "offline"
	approved.Meta = map[string]any{"self_enrolled": true, "approved": true, "server_id": "dev-1", "fingerprint": "fp-1", "public_key": "pk-1", shellTokenHashMetaKey: shellTokenHash(token)}
	raw, err := json.Marshal(enrollmentRows(persistentRegistryState{Agents: map[string]Agent{aid: approved}})[aid])
	if err != nil {
		t.Fatal(err)
	}
	store, err := quorum.OpenOrderedLwwStore(filepath.Join(dir, "ordered-control.json"), "writer-node")
	if err != nil {
		t.Fatal(err)
	}
	if err := commitOrderedChanges(&orderedControl{OrderedLwwStore: store}, []quorum.Mutation{{Namespace: "enrollment", Key: aid, Record: quorum.Record{Value: raw}}}); err != nil {
		t.Fatal(err)
	}
	status := filepath.Join(dir, "status.json")
	if err := os.WriteFile(status, []byte(`{"roles":{"coordinator":{"owner_node_id":"writer-node"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.ordered = &orderedControl{OrderedLwwStore: store, id: "reader-node", statusFile: status}
	if err := s.projectOrdered(store.Records("enrollment")); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/heartbeat", strings.NewReader(`{"name":"phone","mode":"long_poll","server_id":"dev-1","fingerprint":"fp-1","public_key":"pk-1"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("heartbeat status=%d body=%s", w.Code, w.Body.String())
	}

	var disk persistentRegistryState
	if err := readAccessStateJSON(s.registryStatePath(), 16<<20, &disk); err != nil {
		t.Fatal(err)
	}
	if disk.SavedAt == 0 {
		t.Fatal("reader heartbeat did not save the registry state")
	}
	if got := disk.Agents[aid].Status; got == "awaiting_approval" {
		t.Fatalf("disk status = %q, want approved liveness", got)
	}
	if got := s.agents[aid].Status; got == "awaiting_approval" {
		t.Fatalf("reader agent status = %q, want approved liveness", got)
	}
}
