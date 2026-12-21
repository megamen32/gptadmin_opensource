package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
)

// These are component regressions with real handlers, HTTP and private stores.
// Native executable acceptance is a separate release gate.
func orderedMemberFixtureView(t *testing.T, member *Server, owner string) func(string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "status.json")
	store, err := quorum.OpenOrderedLwwStore(filepath.Join(t.TempDir(), "ordered.json"), "member-mesh")
	if err != nil {
		t.Fatal(err)
	}
	member.ordered = &orderedControl{OrderedLwwStore: store, id: "member-mesh", statusFile: path}
	set := func(owner string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(`{"alive_table":{"member-mesh":{},"writer-mesh":{}},"roles":{"coordinator":{"owner_node_id":"`+owner+`"}}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	set(owner)
	return set
}

func TestOrderedPromotedWriterKeepsEnrolledBearerSource(t *testing.T) {
	writer, member, token, key := bearerAdmissionNodes(t)
	source := member.authState.WriterID
	orderedMemberFixtureView(t, writer, "member-mesh")
	writer.cfg.AuthMode, writer.cfg.AuthSourceID = "reader", source
	writer.cfg.LegacyMemberControlSource = source
	writer.authLocalID = "replacement-executor"
	writer.authState.ReadOnly = true
	if err := writer.reconcileOrderedAuthority(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	if !member.mcpAuth(response, request) || AccessProfileIDFromRequest(request) != "fixture" {
		t.Fatalf("promoted writer rejected original profile: %d %s", response.Code, response.Body.String())
	}
	got := membershipHTTP(writer, "GET", "/admin/api/nodes/control-snapshot", key, nil)
	var snapshot controlSnapshot
	if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &snapshot) != nil || snapshot.Bundle.WriterID != source || snapshot.Generation != member.authState.Generation {
		t.Fatalf("promoted writer lost enrolled snapshot source: %d", got.Code)
	}
	if writer.authState.WriterID != writer.authLocalID || writer.authState.ReadOnly {
		t.Fatal("logical source replaced physical ownership")
	}
}

func TestOrderedMemberReappliesCurrentSnapshotAfterDemotion(t *testing.T) {
	for _, scenario := range []string{"promotion", "writable-bit"} {
		t.Run(scenario, func(t *testing.T) {
			writer, member, token, _ := bearerAdmissionNodes(t)
			original := member.authState
			setOwner := orderedMemberFixtureView(t, member, "member-mesh")
			if scenario == "promotion" {
				if err := member.reconcileOrderedAuthority(); err != nil {
					t.Fatal(err)
				}
				if member.authState.WriterID != member.authLocalID || member.authState.ReadOnly {
					t.Fatal("promotion fixture did not change authority")
				}
			} else {
				member.mu.Lock()
				member.authState.ReadOnly = false
				member.mu.Unlock()
			}
			setOwner("writer-mesh")
			member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, true)
			member.mu.Lock()
			state := member.authState
			member.mu.Unlock()
			if state.WriterID != original.WriterID || !state.ReadOnly || state.Pending || state.Generation != original.Generation || state.Digest != original.Digest {
				t.Fatalf("same-generation snapshot did not restore enrolled reader: writer=%q readonly=%t pending=%t generation=%d", state.WriterID, state.ReadOnly, state.Pending, state.Generation)
			}
			request := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
			request.Header.Set("Authorization", "Bearer "+token)
			response := httptest.NewRecorder()
			if !member.mcpAuth(response, request) {
				t.Fatalf("original caller was not restored: %d %s", response.Code, response.Body.String())
			}
			if authorizeToolCall(request, "shell:other", "shell_exec") == nil {
				t.Fatal("recovery expanded the caller's target scope")
			}
			if got := writer.writerAuthGeneration(); got != original.Generation {
				t.Fatal("recovery required changing writer generation")
			}
		})
	}
}

func TestOrderedMemberStartsHeartbeatWithReplicatedMembership(t *testing.T) {
	writer, member, _, _ := bearerAdmissionNodes(t)
	orderedMemberFixtureView(t, member, "writer-mesh")
	replica, err := loadNodeMembershipState(writer.membershipStatePath())
	if err != nil {
		t.Fatal(err)
	}
	member.membership = replica
	member.cfg.NodeHeartbeatInterval = time.Second
	started := time.Now()
	writer.membershipMu.Lock()
	writer.membership.Nodes[member.nodeIdentity.NodeID].State = nodeStateOffline
	writer.membership.Nodes[member.nodeIdentity.NodeID].LeaseExpires = started.Add(-time.Minute)
	writer.membershipMu.Unlock()
	member.startMembershipLoops()
	defer member.stopMembershipLoops()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		writer.membershipMu.Lock()
		enrolled := writer.membership.Nodes[member.nodeIdentity.NodeID]
		ready := enrolled.State == nodeStateReady && enrolled.LastSeen.After(started) && enrolled.LeaseExpires.After(started)
		writer.membershipMu.Unlock()
		if ready {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("ordered membership replica suppressed the node's authenticated heartbeat")
}

func TestOrderedCoordinatorDoesNotHeartbeatEnrolledWriter(t *testing.T) {
	_, member, _, _ := bearerAdmissionNodes(t)
	orderedMemberFixtureView(t, member, "member-mesh")
	if err := member.reconcileOrderedAuthority(); err != nil {
		t.Fatal(err)
	}
	origin, _ := member.memberWriterRoute(&http.Client{})
	if origin != "" {
		t.Fatal("coordinator still routes its membership sync to the former writer")
	}
}

func TestMemberWithdrawsExplicitlyEmptyQuorumOrigins(t *testing.T) {
	writer, member, _, _ := bearerAdmissionNodes(t)
	member.nodeIdentity.QuorumHubs = []string{writer.cfg.NodePublicURL}
	member.memberQuorumHubs.Set(member.nodeIdentity.QuorumHubs)
	if member.memberQuorumHubs.Current() == "" {
		t.Fatal("legacy routing fixture is empty")
	}
	member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, true)
	if member.memberQuorumHubs.Current() != "" || len(member.nodeIdentity.QuorumHubs) != 0 {
		t.Fatal("authenticated writer withdrew quorum origins but legacy queue routing remains active")
	}
	persisted := loadNodeIdentityFile(member.nodeIdentityPath())
	if persisted == nil || len(persisted.QuorumHubs) != 0 {
		t.Fatal("withdrawal was not persisted for restart")
	}
}

func TestMemberPreservesAbsentOrMalformedQuorumOrigins(t *testing.T) {
	for _, scenario := range []string{"omitted", "malformed"} {
		t.Run(scenario, func(t *testing.T) {
			writer, member, _, _ := bearerAdmissionNodes(t)
			handler := writer.Handler()
			legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/admin/api/nodes/heartbeat" {
					handler.ServeHTTP(w, r)
					return
				}
				record := httptest.NewRecorder()
				handler.ServeHTTP(record, r)
				if record.Code != http.StatusOK {
					t.Errorf("real heartbeat failed: %d", record.Code)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				var body map[string]any
				if err := json.Unmarshal(record.Body.Bytes(), &body); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if scenario == "omitted" {
					delete(body, "quorum_hubs")
				} else {
					body["quorum_hubs"] = []string{"http://untrusted.invalid"}
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(body)
			}))
			defer legacy.Close()
			member.nodeIdentity.QuorumHubs = []string{legacy.URL}
			member.memberQuorumHubs.Set(member.nodeIdentity.QuorumHubs)
			member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, true)
			if member.memberQuorumHubs.Current() != legacy.URL || len(member.nodeIdentity.QuorumHubs) != 1 || member.nodeIdentity.QuorumHubs[0] != legacy.URL {
				t.Fatal("omitted or invalid metadata erased previously accepted routing")
			}
		})
	}
}
