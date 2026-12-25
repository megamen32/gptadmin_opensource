package hub

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
)

// A follower sees executors too, but an enrollment belongs to the coordinator.
// Its heartbeats must save what it observed and must not try to order a record,
// while an administrative change there still says who the coordinator is.
func TestFollowerHeartbeatSavesObservationsWithoutOrderingEnrollment(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{ConfigDir: dir, ShellToken: strings.Repeat("s", 32), DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	defer s.Close()
	agent := func(id, transport string) Agent {
		return Agent{AgentID: "shell:" + id, Name: "Shell: " + id, Kind: "virtual_shell", Transport: transport, Status: "offline", LastSeen: 100,
			Meta: map[string]any{"approved": true, "server_id": "dev-" + id, "fingerprint": "fp-" + id, "public_key": "pk-" + id}}
	}
	recorded := persistentRegistryState{Agents: map[string]Agent{"shell:moved": agent("moved", "webhook"), "shell:steady": agent("steady", "long_poll")}}
	if err := writeAccessStateJSON(s.registryStatePath(), recorded, 16<<20); err != nil {
		t.Fatal(err)
	}
	for id, a := range recorded.Agents {
		s.agents[id] = &a
	}
	store, err := quorum.OpenOrderedLwwStore(filepath.Join(dir, "ordered-control.json"), "writer-node")
	if err != nil {
		t.Fatal(err)
	}
	status := filepath.Join(dir, "status.json")
	if err := os.WriteFile(status, []byte(`{"roles":{"coordinator":{"owner_node_id":"writer-node"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.ordered = &orderedControl{OrderedLwwStore: store, id: "reader-node", statusFile: status}

	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	for _, id := range []string{"moved", "steady", "stranger"} {
		body, _ := json.Marshal(map[string]string{"name": id, "mode": "long_poll", "server_id": "dev-" + id, "fingerprint": "fp-" + id, "public_key": "pk-" + id})
		req := httptest.NewRequest(http.MethodPost, "/heartbeat", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+strings.Repeat("s", 32))
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s heartbeat status=%d body=%s", id, w.Code, w.Body.String())
		}
	}
	if strings.Contains(logged.String(), "registry state save failed") {
		t.Fatalf("the follower tried to order an enrollment:\n%s", logged.String())
	}
	if n := len(store.Records("enrollment")); n != 0 {
		t.Fatalf("the follower stored %d enrollment records", n)
	}
	var disk persistentRegistryState
	if err := readAccessStateJSON(s.registryStatePath(), 16<<20, &disk); err != nil {
		t.Fatal(err)
	}
	if got := disk.Agents["shell:steady"]; got.Status != "online" || got.LastSeen <= 100 {
		t.Fatalf("observed liveness was not saved: %+v", got)
	}
	if got := disk.Agents["shell:moved"]; got.Transport != "webhook" {
		t.Fatalf("the recorded enrollment changed on a follower: %+v", got)
	}
	if _, exists := disk.Agents["shell:stranger"]; exists {
		t.Fatal("a follower recorded an executor that the coordinator has not enrolled")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.agents["shell:steady"].Name = "Renamed by an administrator"
	if err := s.saveRegistryStateLocked(); err == nil || !strings.Contains(err.Error(), "ordered writer is writer-node") {
		t.Fatalf("an administrative change on a follower returned %v", err)
	}
}

// Enrollment records stay shared for this reason: after the coordinator is
// gone, the next one knows an executor's own credential only from its record.
func TestSuccessorAdmitsExecutorFromSharedEnrollment(t *testing.T) {
	const token = "agent-local-token-0123456789abcdef"
	enrolled := Agent{AgentID: "shell:phone", Name: "Shell: phone", Kind: "virtual_shell", Transport: "long_poll", Status: "offline", LastSeen: 100,
		Meta: map[string]any{"self_enrolled": true, "approved": true, "server_id": "dev-1", "fingerprint": "fp-1", "public_key": "pk-1", shellTokenHashMetaKey: shellTokenHash(token)}}
	row, err := json.Marshal(enrollmentRows(persistentRegistryState{Agents: map[string]Agent{enrolled.AgentID: enrolled}})[enrolled.AgentID])
	if err != nil {
		t.Fatal(err)
	}
	for shared, want := range map[bool]bool{true: true, false: false} {
		dir := t.TempDir()
		s := New(Config{ConfigDir: dir, ShellToken: strings.Repeat("s", 32), DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
		defer s.Close()
		store, err := quorum.OpenOrderedLwwStore(filepath.Join(dir, "ordered-control.json"), "successor")
		if err != nil {
			t.Fatal(err)
		}
		s.ordered = &orderedControl{OrderedLwwStore: store, id: "successor"}
		if shared {
			record := []quorum.Mutation{{Namespace: "enrollment", Key: enrolled.AgentID, Record: quorum.Record{Value: row}}}
			if err := commitOrderedChanges(s.ordered, record); err != nil {
				t.Fatal(err)
			}
			if err := s.projectOrdered(store.Records("enrollment")); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(http.MethodPost, "/heartbeat", strings.NewReader(`{"name":"phone","mode":"long_poll","server_id":"dev-1","fingerprint":"fp-1","public_key":"pk-1"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if got := w.Code == http.StatusOK; got != want {
			t.Fatalf("shared=%t: heartbeat status=%d body=%s", shared, w.Code, w.Body.String())
		}
	}
}
